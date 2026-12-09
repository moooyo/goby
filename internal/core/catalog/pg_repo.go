package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	_ Repository             = (*PGRepository)(nil)
	_ HomeFallbackRepository = (*PGRepository)(nil)
	_ ItemSummaryLoader      = (*PGRepository)(nil)
)

// PGRepository implements Repository against Goby's RFC v1.2 normalized PostgreSQL 17 schema.
type PGRepository struct {
	pool *pgxpool.Pool
}

// NewPGRepository constructs a PostgreSQL 17 catalog repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

func (r *PGRepository) ensurePool() error {
	if r == nil || r.pool == nil {
		return errors.New("catalog: nil pg pool")
	}
	return nil
}

// ListLibraries returns all configured libraries and their current item counts.
func (r *PGRepository) ListLibraries(ctx context.Context) ([]LibraryView, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	const q = `
		SELECT
			l.id,
			l.name,
			l.kind,
			l.default_ordering_scheme,
			COALESCE(c.cnt, 0) AS item_count
		FROM libraries l
		LEFT JOIN (
			SELECT library_id, COUNT(*)::int AS cnt
			FROM catalog_items
			GROUP BY library_id
		) c ON c.library_id = l.id
		ORDER BY l.id ASC
	`
	rows, err := r.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("catalog: list libraries: %w", err)
	}
	defer rows.Close()

	var out []LibraryView
	for rows.Next() {
		var v LibraryView
		var kind, scheme string
		if err := rows.Scan(&v.ID, &v.Name, &kind, &scheme, &v.ItemCount); err != nil {
			return nil, fmt.Errorf("catalog: scan library: %w", err)
		}
		v.Kind = LibraryKind(kind)
		v.DefaultOrdering = OrderingScheme(scheme)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate libraries: %w", err)
	}
	return out, nil
}

// LoadLibraryShard loads all compact ItemSummary records for a single library using
// that library's configured default_ordering_scheme.
func (r *PGRepository) LoadLibraryShard(ctx context.Context, libraryID int64) (LibraryShardData, error) {
	if err := r.ensurePool(); err != nil {
		return LibraryShardData{}, err
	}

	var lib LibraryView
	var kind, scheme string
	err := r.pool.QueryRow(ctx, `
		SELECT id, name, kind, default_ordering_scheme
		FROM libraries
		WHERE id = $1
	`, libraryID).Scan(&lib.ID, &lib.Name, &kind, &scheme)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return LibraryShardData{}, ErrNotFound
		}
		return LibraryShardData{}, fmt.Errorf("catalog: load library %d: %w", libraryID, err)
	}
	lib.Kind = LibraryKind(kind)
	if scheme == "" {
		scheme = string(OrderingAired)
	}
	lib.DefaultOrdering = OrderingScheme(scheme)

	const q = `
		WITH item_durations AS (
			SELECT DISTINCT ON (mv.item_id)
				mv.item_id,
				SUM(ma.duration_ms)::bigint AS duration_ms
			FROM media_assets ma
			JOIN media_versions mv
				ON mv.id = ma.version_id
			WHERE ma.library_id = $1 AND ma.status = 'active'
			GROUP BY mv.item_id, mv.id, mv.is_default
			ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
		)
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags
		FROM catalog_items ci
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = $2
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN item_durations dur
			ON dur.item_id = ci.id
		WHERE ci.library_id = $1
		ORDER BY ci.id ASC
	`
	rows, err := r.pool.Query(ctx, q, libraryID, scheme)
	if err != nil {
		return LibraryShardData{}, fmt.Errorf("catalog: load library shard %d: %w", libraryID, err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryRow(rows)
		if err != nil {
			return LibraryShardData{}, fmt.Errorf("catalog: scan shard item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return LibraryShardData{}, fmt.Errorf("catalog: iterate shard items: %w", err)
	}
	lib.ItemCount = len(items)
	return LibraryShardData{Library: lib, Items: items}, nil
}

// LoadItemSummaries loads compact ItemSummary records for a targeted subset of items
// within libraryID using that library's configured default_ordering_scheme.
func (r *PGRepository) LoadItemSummaries(ctx context.Context, libraryID int64, itemIDs []int64) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if len(itemIDs) == 0 {
		return nil, nil
	}

	const q = `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = COALESCE(NULLIF(l.default_ordering_scheme, ''), 'aired')
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE ci.library_id = $1 AND ci.id = ANY($2::bigint[])
		ORDER BY ci.id ASC
	`
	rows, err := r.pool.Query(ctx, q, libraryID, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("catalog: load item summaries for library %d: %w", libraryID, err)
	}
	defer rows.Close()

	items := make([]ItemSummary, 0, len(itemIDs))
	for rows.Next() {
		it, err := scanItemSummaryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan item summary: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate item summaries: %w", err)
	}
	return items, nil
}

// LoadUserState hydrates all persisted playstate rows for userID from user_item_state.
func (r *PGRepository) LoadUserState(ctx context.Context, userID int64) (map[int64]UserItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	const q = `
		SELECT item_id, watched, position_ms, play_count, favorite, last_played_at
		FROM user_item_state
		WHERE user_id = $1
	`
	rows, err := r.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("catalog: load user state %d: %w", userID, err)
	}
	defer rows.Close()

	states := make(map[int64]UserItemSummary)
	for rows.Next() {
		var itemID int64
		var st UserItemSummary
		var lastPlayed *time.Time
		if err := rows.Scan(
			&itemID,
			&st.Watched,
			&st.PositionMS,
			&st.PlayCount,
			&st.Favorite,
			&lastPlayed,
		); err != nil {
			return nil, fmt.Errorf("catalog: scan user state: %w", err)
		}
		if lastPlayed != nil {
			st.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
		}
		states[itemID] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: iterate user state: %w", err)
	}
	return states, nil
}

// GetItemDetail hydrates full rich metadata, media versions/assets/streams,
// entity credits, and timed markers for itemID on demand.
func (r *PGRepository) GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}

	const baseQ = `
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.overview, ''),
			COALESCE(cm.tagline, ''),
			COALESCE(cm.genres, '{}'),
			COALESCE(cm.tags, '{}'),
			COALESCE(cm.studio_names, '{}'),
			COALESCE(cm.external_ids, '{}'::jsonb),
			COALESCE(cm.ratings, '{}'::jsonb)
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE ci.id = $1
	`

	var (
		detail          ItemDetail
		kind            string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		addedAt         time.Time
		seriesID        *int64
		parentID        *int64
		groupNum        *int32
		itemNum         *int32
		extRaw          []byte
		ratingsRaw      []byte
	)

	err := r.pool.QueryRow(ctx, baseQ, itemID).Scan(
		&detail.ID,
		&detail.LibraryID,
		&kind,
		&detail.Title,
		&detail.SortTitle,
		&detail.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&addedAt,
		&detail.PosterBlobKey,
		&detail.BackdropBlobKey,
		&detail.DurationMS,
		&seriesID,
		&parentID,
		&groupNum,
		&itemNum,
		&detail.Overview,
		&detail.Tagline,
		&detail.Genres,
		&detail.Tags,
		&detail.Studios,
		&extRaw,
		&ratingsRaw,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("catalog: get item detail %d: %w", itemID, err)
	}

	detail.Kind = ItemKind(kind)
	detail.AddedAtUnix = addedAt.UTC().UnixMilli()
	if releaseYear != nil {
		detail.ReleaseYear = *releaseYear
	}
	if premiereDate != nil {
		detail.PremiereDate = premiereDate.UTC().Format("2006-01-02")
	}
	if parentalRating != nil {
		detail.ParentalRating = *parentalRating
	}
	if communityRating != nil {
		detail.CommunityRating = *communityRating
	}
	if seriesID != nil {
		detail.SeriesID = *seriesID
	}
	if parentID != nil {
		detail.ParentID = *parentID
	}
	if groupNum != nil {
		detail.GroupNum = *groupNum
	}
	if itemNum != nil {
		detail.ItemNum = *itemNum
	}
	if len(detail.Tags) > 0 {
		detail.ItemSummary.Tags = append([]string(nil), detail.Tags...)
	}
	if len(extRaw) > 0 {
		var m map[string]string
		if err := json.Unmarshal(extRaw, &m); err == nil && len(m) > 0 {
			detail.ExternalIDs = m
		}
	}
	if len(ratingsRaw) > 0 {
		var m map[string]float32
		if err := json.Unmarshal(ratingsRaw, &m); err == nil && len(m) > 0 {
			detail.Ratings = m
		}
	}

	// Load media_versions -> media_assets -> media_streams + media_markers.
	if err := r.loadMediaHierarchy(ctx, &detail); err != nil {
		return nil, err
	}
	// Load entities via item_entities.
	if err := r.loadItemEntities(ctx, &detail); err != nil {
		return nil, err
	}
	return &detail, nil
}

func (r *PGRepository) loadMediaHierarchy(ctx context.Context, detail *ItemDetail) error {
	vRows, err := r.pool.Query(ctx, `
		SELECT id, item_id, label, is_default
		FROM media_versions
		WHERE item_id = $1
		ORDER BY is_default DESC, id ASC
	`, detail.ID)
	if err != nil {
		return fmt.Errorf("catalog: load media_versions for item %d: %w", detail.ID, err)
	}
	defer vRows.Close()

	var versionIDs []int64
	versionIdx := make(map[int64]int)
	for vRows.Next() {
		var mv MediaVersion
		if err := vRows.Scan(&mv.ID, &mv.ItemID, &mv.Label, &mv.IsDefault); err != nil {
			return fmt.Errorf("catalog: scan media_version: %w", err)
		}
		versionIdx[mv.ID] = len(detail.Versions)
		versionIDs = append(versionIDs, mv.ID)
		detail.Versions = append(detail.Versions, mv)
	}
	if err := vRows.Err(); err != nil {
		return err
	}
	if len(versionIDs) == 0 {
		return nil
	}

	aRows, err := r.pool.Query(ctx, `
		SELECT
			id, version_id, part_index, library_id, rel_path, file_size, mtime_ns,
			fingerprint, container, duration_ms, bitrate_bps, media_revision, status, probe_source
		FROM media_assets
		WHERE version_id = ANY($1)
		ORDER BY version_id ASC, part_index ASC, id ASC
	`, versionIDs)
	if err != nil {
		return fmt.Errorf("catalog: load media_assets for item %d: %w", detail.ID, err)
	}
	defer aRows.Close()

	type assetLoc struct {
		vIdx int
		aIdx int
	}
	var assetIDs []int64
	assetLocs := make(map[int64]assetLoc)
	for aRows.Next() {
		var ma MediaAsset
		if err := aRows.Scan(
			&ma.ID, &ma.VersionID, &ma.PartIndex, &ma.LibraryID, &ma.RelPath,
			&ma.FileSize, &ma.MtimeNS, &ma.Fingerprint, &ma.Container,
			&ma.DurationMS, &ma.BitrateBPS, &ma.MediaRevision, &ma.Status, &ma.ProbeSource,
		); err != nil {
			return fmt.Errorf("catalog: scan media_asset: %w", err)
		}
		vIdx, ok := versionIdx[ma.VersionID]
		if !ok {
			continue
		}
		aIdx := len(detail.Versions[vIdx].Assets)
		detail.Versions[vIdx].Assets = append(detail.Versions[vIdx].Assets, ma)
		assetLocs[ma.ID] = assetLoc{vIdx: vIdx, aIdx: aIdx}
		assetIDs = append(assetIDs, ma.ID)
	}
	if err := aRows.Err(); err != nil {
		return err
	}
	if len(assetIDs) == 0 {
		return nil
	}

	sRows, err := r.pool.Query(ctx, `
		SELECT
			asset_id, stream_index, kind, codec, profile, bit_depth, chroma,
			width, height, color_space, color_transfer, dv_profile, is_interlaced,
			channels, channel_layout, sample_rate, language, title,
			is_default, is_forced, is_external, blob_key
		FROM media_streams
		WHERE asset_id = ANY($1)
		ORDER BY asset_id ASC, stream_index ASC
	`, assetIDs)
	if err != nil {
		return fmt.Errorf("catalog: load media_streams for item %d: %w", detail.ID, err)
	}
	defer sRows.Close()

	for sRows.Next() {
		var ms MediaStream
		if err := sRows.Scan(
			&ms.AssetID, &ms.StreamIndex, &ms.Kind, &ms.Codec, &ms.Profile,
			&ms.BitDepth, &ms.Chroma, &ms.Width, &ms.Height,
			&ms.ColorSpace, &ms.ColorTransfer, &ms.DVProfile, &ms.IsInterlaced,
			&ms.Channels, &ms.ChannelLayout, &ms.SampleRate, &ms.Language, &ms.Title,
			&ms.IsDefault, &ms.IsForced, &ms.IsExternal, &ms.BlobKey,
		); err != nil {
			return fmt.Errorf("catalog: scan media_stream: %w", err)
		}
		if loc, ok := assetLocs[ms.AssetID]; ok {
			detail.Versions[loc.vIdx].Assets[loc.aIdx].Streams = append(
				detail.Versions[loc.vIdx].Assets[loc.aIdx].Streams, ms,
			)
		}
	}
	if err := sRows.Err(); err != nil {
		return err
	}

	attRows, err := r.pool.Query(ctx, `
		SELECT asset_id, filename, mime_type, blob_key
		FROM media_attachments
		WHERE asset_id = ANY($1)
		ORDER BY asset_id ASC, filename ASC
	`, assetIDs)
	if err != nil {
		return fmt.Errorf("catalog: load media_attachments for item %d: %w", detail.ID, err)
	}
	defer attRows.Close()

	for attRows.Next() {
		var att MediaAttachment
		if err := attRows.Scan(&att.AssetID, &att.Filename, &att.MimeType, &att.BlobKey); err != nil {
			return fmt.Errorf("catalog: scan media_attachment: %w", err)
		}
		if loc, ok := assetLocs[att.AssetID]; ok {
			detail.Versions[loc.vIdx].Assets[loc.aIdx].Attachments = append(
				detail.Versions[loc.vIdx].Assets[loc.aIdx].Attachments, att,
			)
		}
	}
	if err := attRows.Err(); err != nil {
		return err
	}

	mRows, err := r.pool.Query(ctx, `
		SELECT asset_id, kind, start_ms, end_ms, title, source
		FROM media_markers
		WHERE asset_id = ANY($1)
		ORDER BY start_ms ASC, kind ASC
	`, assetIDs)
	if err != nil {
		return fmt.Errorf("catalog: load media_markers for item %d: %w", detail.ID, err)
	}
	defer mRows.Close()

	for mRows.Next() {
		var mm MediaMarker
		if err := mRows.Scan(&mm.AssetID, &mm.Kind, &mm.StartMS, &mm.EndMS, &mm.Title, &mm.Source); err != nil {
			return fmt.Errorf("catalog: scan media_marker: %w", err)
		}
		detail.Markers = append(detail.Markers, mm)
	}
	return mRows.Err()
}

func (r *PGRepository) loadItemEntities(ctx context.Context, detail *ItemDetail) error {
	rows, err := r.pool.Query(ctx, `
		SELECT
			e.id, e.kind, e.name, ie.role, ie.character_name, ie.sort_order, e.image_blob_key
		FROM item_entities ie
		JOIN entities e ON e.id = ie.entity_id
		WHERE ie.item_id = $1
		ORDER BY ie.sort_order ASC, e.id ASC
	`, detail.ID)
	if err != nil {
		return fmt.Errorf("catalog: load item_entities for item %d: %w", detail.ID, err)
	}
	defer rows.Close()

	for rows.Next() {
		var ec EntityCredit
		if err := rows.Scan(
			&ec.EntityID, &ec.Kind, &ec.Name, &ec.Role, &ec.CharacterName, &ec.SortOrder, &ec.ImageBlobKey,
		); err != nil {
			return fmt.Errorf("catalog: scan item_entity: %w", err)
		}
		detail.Entities = append(detail.Entities, ec)
	}
	return rows.Err()
}

// QueryLibraryFallback serves single-library browse queries directly from normalized
// PostgreSQL 17 indexes when a library's CQRS shard is degraded or unloaded.
func (r *PGRepository) QueryLibraryFallback(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) ([]ItemSummary, int, error) {
	if err := r.ensurePool(); err != nil {
		return nil, 0, err
	}
	if !access.AllowsLibrary(libraryID) {
		return nil, 0, ErrForbidden
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}

	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	conds = append(conds, "ci.library_id = "+addArg(libraryID))
	if kind != "" {
		conds = append(conds, "ci.kind = "+addArg(string(kind)))
	}
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	if len(access.BlockedTags) > 0 {
		p := addArg(access.BlockedTags)
		conds = append(conds, fmt.Sprintf("NOT (COALESCE(cm.tags, '{}') && %s::text[])", p))
	}

	whereSQL := strings.Join(conds, " AND ")

	var total int
	countSQL := `
		SELECT COUNT(*)::int
		FROM catalog_items ci
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		WHERE ` + whereSQL
	if err := r.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("catalog: fallback count library %d: %w", libraryID, err)
	}
	if limit == 0 || total == 0 || offset >= total {
		return nil, total, nil
	}

	userArg := addArg(access.UserID)
	limitArg := addArg(limit)
	offsetArg := addArg(offset)
	orderSQL := buildOrderByClause(sortBy, desc)

	selectSQL := fmt.Sprintf(`
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags,
			COALESCE(uis.watched, FALSE),
			COALESCE(uis.position_ms, 0),
			COALESCE(uis.play_count, 0),
			COALESCE(uis.favorite, FALSE),
			uis.last_played_at
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis
			ON uis.item_id = ci.id AND uis.user_id = %s
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE %s
		ORDER BY %s
		LIMIT %s OFFSET %s
	`, userArg, whereSQL, orderSQL, limitArg, offsetArg)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: fallback query library %d: %w", libraryID, err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("catalog: scan fallback item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// QueryHomeFallback serves Home Resume, NextUp, and Latest sections directly from
// PostgreSQL 17 for degraded or unloaded libraries while enforcing UserAccess RBAC.
func (r *PGRepository) QueryHomeFallback(
	ctx context.Context,
	access UserAccess,
	libraryIDs []int64,
	limit int,
) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error) {
	if err := r.ensurePool(); err != nil {
		return nil, nil, nil, err
	}
	if limit <= 0 || len(libraryIDs) == 0 {
		return nil, nil, nil, nil
	}

	allowedLibs := make([]int64, 0, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowedLibs = append(allowedLibs, id)
		}
	}
	if len(allowedLibs) == 0 {
		return nil, nil, nil, nil
	}

	if access.UserID != 0 {
		resume, err = r.queryHomeResume(ctx, access, allowedLibs, limit)
		if err != nil {
			return nil, nil, nil, err
		}
		nextUp, err = r.queryHomeNextUp(ctx, access, allowedLibs, limit)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	latest, err = r.queryHomeLatest(ctx, access, allowedLibs, limit)
	if err != nil {
		return nil, nil, nil, err
	}
	return resume, nextUp, latest, nil
}

func (r *PGRepository) queryHomeResume(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libsArg := addArg(libraryIDs)
	var conds []string
	conds = append(conds,
		fmt.Sprintf("uis.user_id = %s", userArg),
		"uis.position_ms > 0",
		"NOT uis.watched",
		"ci.kind IN ('movie', 'episode', 'track', 'other')",
		fmt.Sprintf("ci.library_id = ANY(%s)", libsArg),
	)
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	if len(access.BlockedTags) > 0 {
		p := addArg(access.BlockedTags)
		conds = append(conds, fmt.Sprintf("NOT (COALESCE(cm.tags, '{}') && %s::text[])", p))
	}
	limitArg := addArg(limit)

	selectSQL := fmt.Sprintf(`
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags,
			uis.watched,
			uis.position_ms,
			uis.play_count,
			uis.favorite,
			uis.last_played_at
		FROM user_item_state uis
		JOIN catalog_items ci ON ci.id = uis.item_id
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE %s
		ORDER BY uis.last_played_at DESC NULLS LAST, ci.id DESC
		LIMIT %s
	`, strings.Join(conds, " AND "), limitArg)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: home fallback resume: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan home fallback resume: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *PGRepository) queryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libsArg := addArg(libraryIDs)
	var conds []string
	conds = append(conds,
		fmt.Sprintf("ci.library_id = ANY(%s)", libsArg),
		"ci.kind <> 'season'",
	)
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	if len(access.BlockedTags) > 0 {
		p := addArg(access.BlockedTags)
		conds = append(conds, fmt.Sprintf("NOT (COALESCE(cm.tags, '{}') && %s::text[])", p))
	}
	limitArg := addArg(limit)

	selectSQL := fmt.Sprintf(`
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags,
			COALESCE(uis.watched, FALSE),
			COALESCE(uis.position_ms, 0),
			COALESCE(uis.play_count, 0),
			COALESCE(uis.favorite, FALSE),
			uis.last_played_at
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis
			ON uis.item_id = ci.id AND uis.user_id = %s
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE %s
		ORDER BY ci.added_at DESC, ci.id DESC
		LIMIT %s
	`, userArg, strings.Join(conds, " AND "), limitArg)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: home fallback latest: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan home fallback latest: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *PGRepository) queryHomeNextUp(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libsArg := addArg(libraryIDs)

	var epAccessConds []string
	var seriesAccessConds []string
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		epAccessConds = append(epAccessConds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
		seriesAccessConds = append(seriesAccessConds, fmt.Sprintf("(s.parental_rating IS NULL OR s.parental_rating <= %s)", p))
	}
	if len(access.BlockedTags) > 0 {
		p := addArg(access.BlockedTags)
		epAccessConds = append(epAccessConds, fmt.Sprintf("NOT (COALESCE(cm.tags, '{}') && %s::text[])", p))
		seriesAccessConds = append(seriesAccessConds, fmt.Sprintf("NOT (COALESCE(sm.tags, '{}') && %s::text[])", p))
	}
	limitArg := addArg(limit)

	epFilterSQL := ""
	if len(epAccessConds) > 0 {
		epFilterSQL = " AND " + strings.Join(epAccessConds, " AND ")
	}
	seriesFilterSQL := ""
	if len(seriesAccessConds) > 0 {
		seriesFilterSQL = " AND " + strings.Join(seriesAccessConds, " AND ")
	}

	selectSQL := fmt.Sprintf(`
		WITH last_watched AS (
			SELECT DISTINCT ON (co.series_id)
				co.series_id,
				co.scheme,
				co.group_num AS last_group_num,
				co.item_num  AS last_item_num,
				ci.id        AS last_ep_id,
				uis.last_played_at AS series_last_played_at
			FROM user_item_state uis
			JOIN catalog_items ci ON ci.id = uis.item_id
			JOIN libraries l ON l.id = ci.library_id
			JOIN catalog_orderings co
				ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
			LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
			JOIN catalog_items s ON s.id = co.series_id
			LEFT JOIN catalog_metadata sm ON sm.item_id = s.id
			WHERE uis.user_id = %s
			  AND uis.watched = TRUE
			  AND ci.kind = 'episode'
			  AND ci.library_id = ANY(%s)
			  AND co.series_id IS NOT NULL%s%s
			ORDER BY co.series_id, uis.last_played_at DESC NULLS LAST, co.group_num DESC, co.item_num DESC, ci.id DESC
		),
		next_candidate AS (
			SELECT DISTINCT ON (lw.series_id)
				ci.id,
				lw.series_last_played_at,
				COALESCE(uis.position_ms, 0) AS position_ms
			FROM last_watched lw
			JOIN catalog_orderings co
				ON co.series_id = lw.series_id AND co.scheme = lw.scheme
			JOIN catalog_items ci ON ci.id = co.item_id
			LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
			LEFT JOIN user_item_state uis
				ON uis.item_id = ci.id AND uis.user_id = %s
			WHERE ci.kind = 'episode'
			  AND ci.library_id = ANY(%s)
			  AND (co.group_num, co.item_num, ci.id) > (lw.last_group_num, lw.last_item_num, lw.last_ep_id)
			  AND NOT COALESCE(uis.watched, FALSE)%s
			ORDER BY lw.series_id, co.group_num ASC, co.item_num ASC, ci.id ASC
		)
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags,
			FALSE AS watched,
			0::bigint AS position_ms,
			COALESCE(uis.play_count, 0) AS play_count,
			COALESCE(uis.favorite, FALSE) AS favorite,
			nc.series_last_played_at
		FROM next_candidate nc
		JOIN catalog_items ci ON ci.id = nc.id
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis
			ON uis.item_id = ci.id AND uis.user_id = %s
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE nc.position_ms = 0
		ORDER BY nc.series_last_played_at DESC NULLS LAST, co.series_id ASC, ci.id ASC
		LIMIT %s
	`, userArg, libsArg, epFilterSQL, seriesFilterSQL, userArg, libsArg, epFilterSQL, userArg, limitArg)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: home fallback next up: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan home fallback next up: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// QueryLongTail executes arbitrary multi-facet queries (genre, tags, person/entity,
// release year range, video codec/resolution, watched/favorite state) directly
// against PostgreSQL 17 indexes.
func (r *PGRepository) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if err := r.ensurePool(); err != nil {
		return nil, 0, err
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Limit < 0 {
		filter.Limit = 0
	}

	// Intersect requested libraries with user's authorized libraries.
	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		for _, id := range filter.LibraryIDs {
			if access.AllowsLibrary(id) {
				allowedLibs = append(allowedLibs, id)
			}
		}
		if len(allowedLibs) == 0 {
			return nil, 0, nil
		}
	} else if !access.AllLibraries {
		for id := range access.AllowedLibraries {
			allowedLibs = append(allowedLibs, id)
		}
		if len(allowedLibs) == 0 {
			return nil, 0, nil
		}
	}

	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)

	if len(allowedLibs) > 0 {
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s)", addArg(allowedLibs)))
	}
	if len(filter.Kinds) > 0 {
		ks := make([]string, len(filter.Kinds))
		for i, k := range filter.Kinds {
			ks[i] = string(k)
		}
		conds = append(conds, fmt.Sprintf("ci.kind = ANY(%s)", addArg(ks)))
	}
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	if len(access.BlockedTags) > 0 {
		p := addArg(access.BlockedTags)
		conds = append(conds, fmt.Sprintf("NOT (COALESCE(cm.tags, '{}') && %s::text[])", p))
	}
	if len(filter.Genres) > 0 {
		conds = append(conds, fmt.Sprintf("COALESCE(cm.genres, '{}') && %s::text[]", addArg(filter.Genres)))
	}
	if len(filter.Tags) > 0 {
		conds = append(conds, fmt.Sprintf("COALESCE(cm.tags, '{}') && %s::text[]", addArg(filter.Tags)))
	}
	if filter.EntityID != 0 {
		conds = append(conds, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM item_entities ie WHERE ie.item_id = ci.id AND ie.entity_id = %s)",
			addArg(filter.EntityID),
		))
	}
	if filter.YearMin != nil {
		conds = append(conds, fmt.Sprintf("ci.release_year >= %s", addArg(*filter.YearMin)))
	}
	if filter.YearMax != nil {
		conds = append(conds, fmt.Sprintf("ci.release_year <= %s", addArg(*filter.YearMax)))
	}
	if filter.Codec != "" || filter.MinHeight > 0 || filter.MaxHeight > 0 {
		var streamConds []string
		streamConds = append(streamConds, "ms.kind = 'video'")
		if filter.Codec != "" {
			streamConds = append(streamConds, fmt.Sprintf("lower(ms.codec) = lower(%s)", addArg(filter.Codec)))
		}
		if filter.MinHeight > 0 {
			streamConds = append(streamConds, fmt.Sprintf("ms.height >= %s", addArg(filter.MinHeight)))
		}
		if filter.MaxHeight > 0 {
			streamConds = append(streamConds, fmt.Sprintf("ms.height <= %s", addArg(filter.MaxHeight)))
		}
		conds = append(conds, fmt.Sprintf(`EXISTS (
			SELECT 1
			FROM media_versions mv
			JOIN media_assets ma ON ma.version_id = mv.id AND ma.status = 'active'
			JOIN media_streams ms ON ms.asset_id = ma.id
			WHERE mv.item_id = ci.id AND %s
		)`, strings.Join(streamConds, " AND ")))
	}
	if filter.Watched != nil {
		if *filter.Watched {
			conds = append(conds, "COALESCE(uis.watched, FALSE) = TRUE")
		} else {
			conds = append(conds, "COALESCE(uis.watched, FALSE) = FALSE")
		}
	}
	if filter.Favorite != nil {
		if *filter.Favorite {
			conds = append(conds, "COALESCE(uis.favorite, FALSE) = TRUE")
		} else {
			conds = append(conds, "COALESCE(uis.favorite, FALSE) = FALSE")
		}
	}

	whereSQL := "TRUE"
	if len(conds) > 0 {
		whereSQL = strings.Join(conds, " AND ")
	}

	var total int
	countSQL := fmt.Sprintf(`
		SELECT COUNT(*)::int
		FROM catalog_items ci
		LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = %s
		WHERE %s
	`, userArg, whereSQL)
	if err := r.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("catalog: long-tail count: %w", err)
	}
	if filter.Limit == 0 || total == 0 || filter.Offset >= total {
		return nil, total, nil
	}

	limitArg := addArg(filter.Limit)
	offsetArg := addArg(filter.Offset)
	orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)

	selectSQL := fmt.Sprintf(`
		SELECT
			ci.id,
			ci.library_id,
			ci.kind,
			ci.title,
			ci.sort_title,
			ci.original_title,
			ci.release_year,
			ci.premiere_date,
			ci.parental_rating,
			ci.community_rating,
			ci.added_at,
			COALESCE(cm.artwork->>'poster', '') AS poster_blob_key,
			COALESCE(cm.artwork->>'backdrop', '') AS backdrop_blob_key,
			COALESCE(dur.duration_ms, 0) AS duration_ms,
			co.series_id,
			co.parent_id,
			co.group_num,
			co.item_num,
			COALESCE(cm.tags, '{}') AS tags,
			COALESCE(uis.watched, FALSE),
			COALESCE(uis.position_ms, 0),
			COALESCE(uis.play_count, 0),
			COALESCE(uis.favorite, FALSE),
			uis.last_played_at
		FROM catalog_items ci
		JOIN libraries l ON l.id = ci.library_id
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		LEFT JOIN catalog_metadata cm
			ON cm.item_id = ci.id
		LEFT JOIN user_item_state uis
			ON uis.item_id = ci.id AND uis.user_id = %s
		LEFT JOIN LATERAL (
			SELECT COALESCE(SUM(ma.duration_ms), 0)::bigint AS duration_ms
			FROM media_versions mv
			JOIN media_assets ma
				ON ma.version_id = mv.id AND ma.status = 'active'
			WHERE mv.item_id = ci.id
			GROUP BY mv.id, mv.is_default
			ORDER BY mv.is_default DESC, mv.id ASC
			LIMIT 1
		) dur ON TRUE
		WHERE %s
		ORDER BY %s
		LIMIT %s OFFSET %s
	`, userArg, whereSQL, orderSQL, limitArg, offsetArg)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: long-tail query: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("catalog: scan long-tail item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func buildOrderByClause(sortBy SortField, desc bool) string {
	switch sortBy {
	case SortByAddedAt:
		if desc {
			return "ci.added_at DESC, ci.id DESC"
		}
		return "ci.added_at ASC, ci.id ASC"
	case SortByPremiereDate:
		if desc {
			return "ci.premiere_date DESC NULLS LAST, ci.release_year DESC NULLS LAST, ci.id DESC"
		}
		return "ci.premiere_date ASC NULLS LAST, ci.release_year ASC NULLS LAST, ci.id ASC"
	case SortByCommunityRating:
		if desc {
			return "ci.community_rating DESC NULLS LAST, ci.id DESC"
		}
		return "ci.community_rating ASC NULLS LAST, ci.id ASC"
	default: // SortBySortTitle
		if desc {
			return `lower(ci.sort_title) COLLATE "C" DESC, ci.id DESC`
		}
		return `lower(ci.sort_title) COLLATE "C" ASC, ci.id ASC`
	}
}

func scanItemSummaryRow(rows pgx.Rows) (ItemSummary, error) {
	var (
		it              ItemSummary
		kind            string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		addedAt         time.Time
		seriesID        *int64
		parentID        *int64
		groupNum        *int32
		itemNum         *int32
	)
	if err := rows.Scan(
		&it.ID,
		&it.LibraryID,
		&kind,
		&it.Title,
		&it.SortTitle,
		&it.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&addedAt,
		&it.PosterBlobKey,
		&it.BackdropBlobKey,
		&it.DurationMS,
		&seriesID,
		&parentID,
		&groupNum,
		&itemNum,
		&it.Tags,
	); err != nil {
		return ItemSummary{}, err
	}
	applyScannedItemFields(&it, kind, releaseYear, premiereDate, parentalRating, communityRating, addedAt, seriesID, parentID, groupNum, itemNum)
	return it, nil
}

func scanItemSummaryWithUserRow(rows pgx.Rows) (ItemSummary, error) {
	var (
		it              ItemSummary
		kind            string
		releaseYear     *int16
		premiereDate    *time.Time
		parentalRating  *int16
		communityRating *float32
		addedAt         time.Time
		seriesID        *int64
		parentID        *int64
		groupNum        *int32
		itemNum         *int32
		lastPlayed      *time.Time
	)
	if err := rows.Scan(
		&it.ID,
		&it.LibraryID,
		&kind,
		&it.Title,
		&it.SortTitle,
		&it.OriginalTitle,
		&releaseYear,
		&premiereDate,
		&parentalRating,
		&communityRating,
		&addedAt,
		&it.PosterBlobKey,
		&it.BackdropBlobKey,
		&it.DurationMS,
		&seriesID,
		&parentID,
		&groupNum,
		&itemNum,
		&it.Tags,
		&it.UserState.Watched,
		&it.UserState.PositionMS,
		&it.UserState.PlayCount,
		&it.UserState.Favorite,
		&lastPlayed,
	); err != nil {
		return ItemSummary{}, err
	}
	applyScannedItemFields(&it, kind, releaseYear, premiereDate, parentalRating, communityRating, addedAt, seriesID, parentID, groupNum, itemNum)
	if lastPlayed != nil {
		it.UserState.LastPlayedUnix = lastPlayed.UTC().UnixMilli()
	}
	return it, nil
}

func applyScannedItemFields(
	it *ItemSummary,
	kind string,
	releaseYear *int16,
	premiereDate *time.Time,
	parentalRating *int16,
	communityRating *float32,
	addedAt time.Time,
	seriesID *int64,
	parentID *int64,
	groupNum *int32,
	itemNum *int32,
) {
	it.Kind = ItemKind(kind)
	it.AddedAtUnix = addedAt.UTC().UnixMilli()
	if releaseYear != nil {
		it.ReleaseYear = *releaseYear
	}
	if premiereDate != nil {
		it.PremiereDate = premiereDate.UTC().Format("2006-01-02")
	}
	if parentalRating != nil {
		it.ParentalRating = *parentalRating
	}
	if communityRating != nil {
		it.CommunityRating = *communityRating
	}
	if seriesID != nil {
		it.SeriesID = *seriesID
	}
	if parentID != nil {
		it.ParentID = *parentID
	}
	if groupNum != nil {
		it.GroupNum = *groupNum
	}
	if itemNum != nil {
		it.ItemNum = *itemNum
	}
}
