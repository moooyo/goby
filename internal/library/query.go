package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library/catalogmodel"
	"github.com/moooyo/goby/internal/media"
)

const itemMetadataColumn = `COALESCE((SELECT ms.effective FROM item_metadata_state ms WHERE ms.item_id = i.id), i.local_metadata)`

const itemProjectedMetadataColumn = `CASE WHEN i.type='Series' AND i.is_folder THEN
	COALESCE(NULLIF(` + itemMetadataColumn + `,'null'::jsonb),'{}'::jsonb) || jsonb_build_object('DisplayOrder',
		COALESCE((SELECT display_order FROM series_display_orders WHERE series_id=i.id),'Aired'))
	ELSE ` + itemMetadataColumn + ` END`

var itemAlbumChildCountColumn = `CASE WHEN i.type = 'MusicAlbum' AND i.is_folder THEN
		(SELECT count(*) FROM items child WHERE child.parent_id = i.id AND child.library_id = i.library_id AND ` + ordinaryItemSQL("child") + `)
	END`

var itemColumns = `i.id, i.library_id, COALESCE(i.parent_id, ''), i.name,
	i.sort_name, i.type, i.path, i.overview, i.is_folder, i.index_number,
	i.parent_index_number, i.created_at, i.media,
	` + itemProjectedMetadataColumn + `, ` + itemEntitiesColumn + `,
	` + itemAlbumChildCountColumn + `, ` + itemAlbumColumn + `, ` + itemTVParentsColumn + `, ` + itemIntroColumn + `, ` + itemCreditsColumn

var itemAlbumAncestorsSQL = `WITH RECURSIVE album_ancestors AS (
		SELECT parent.id, parent.parent_id, parent.name, parent.type, parent.is_folder,
			ARRAY[i.id, parent.id] AS visited, 1 AS depth
		FROM items parent WHERE parent.id = i.parent_id AND parent.library_id = i.library_id AND parent.id <> i.id AND ` + ordinaryItemSQL("parent") + `
		UNION ALL
		SELECT parent.id, parent.parent_id, parent.name, parent.type, parent.is_folder,
			ancestor.visited || parent.id, ancestor.depth + 1
		FROM album_ancestors ancestor JOIN items parent ON parent.id = ancestor.parent_id
		WHERE parent.library_id = i.library_id AND NOT (ancestor.type = 'MusicAlbum' AND ancestor.is_folder)
			AND NOT parent.id = ANY(ancestor.visited) AND ` + ordinaryItemSQL("parent") + `
	) `

var itemAlbumColumn = `CASE WHEN i.type IN ('Audio', 'MusicVideo') THEN (` + itemAlbumAncestorsSQL + `
	SELECT jsonb_build_object('ID', id, 'Name', name, 'AlbumArtists', (
		SELECT COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
			ORDER BY association.position, entity.id), '[]'::jsonb)
		FROM item_entities association JOIN catalog_entities entity ON entity.id = association.entity_id
		WHERE association.item_id = album_ancestors.id AND entity.kind = 'MusicArtist'
			AND association.credit_group = 2 AND association.credit_type = 'AlbumArtist'
	)) FROM album_ancestors
	WHERE type = 'MusicAlbum' AND is_folder ORDER BY depth LIMIT 1
) END`

const itemEntitiesColumn = `(SELECT jsonb_build_object(
	'Genres', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY association.position, entity.id) FILTER (WHERE entity.kind = 'Genre'), '[]'::jsonb),
	'Tags', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY lower(association.display_name), entity.id, association.position) FILTER (WHERE entity.kind = 'Tag'), '[]'::jsonb),
	'Studios', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY association.position, entity.id) FILTER (WHERE entity.kind = 'Studio'), '[]'::jsonb),
	'Artists', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY association.position, entity.id) FILTER (WHERE entity.kind = 'MusicArtist' AND association.credit_group = 1 AND association.credit_type = 'Artist'), '[]'::jsonb),
	'AlbumArtists', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id, 'Name', association.display_name)
		ORDER BY association.position, entity.id) FILTER (WHERE entity.kind = 'MusicArtist' AND association.credit_group = 2 AND association.credit_type = 'AlbumArtist'), '[]'::jsonb),
	'People', COALESCE(jsonb_agg(jsonb_build_object('ID', entity.id::text, 'Name', association.display_name,
		'Role', association.role, 'Type', association.credit_type, 'SortOrder', association.sort_order)
		ORDER BY association.sort_order ASC NULLS LAST, association.position, entity.id) FILTER (WHERE entity.kind = 'Person'), '[]'::jsonb)
	) FROM item_entities association JOIN catalog_entities entity ON entity.id = association.entity_id
	WHERE association.item_id = i.id)`

const libraryColumns = `l.id, l.name, l.collection_type,
	COALESCE((SELECT array_agg(r.path ORDER BY r.path) FROM library_roots r
		WHERE r.library_id = l.id), '{}'::text[]), l.created_at, l.last_scan_at,
	l.revision::text, l.options`

type libraryAccess struct {
	all           bool
	folders       []string
	canPlay       bool
	userID        string
	administrator bool
	policy        identity.ManagedPolicy
	// Snapshot-exact flags proved inside a RepeatableRead transaction:
	// true only when both theme tables, both extra tables, or media_collections
	// are empty in the current MVCC snapshot.
	noThemes      bool
	noExtras      bool
	noCollections bool
}

func queryHasCacheableShape(query Query) bool {
	return len(query.Ids) == 0 && !query.expectedEpisodePopulation &&
		len(query.ExcludeItemTypes) == 0 && len(query.Years) == 0 &&
		len(query.ExcludeItemIds) == 0 && len(query.ExtendedVideoTypes) == 0 &&
		query.MinPremiereDate == nil && query.MaxPremiereDate == nil &&
		query.MinDateCreated == nil && query.MaxDateCreated == nil &&
		query.MinCommunityRating == nil &&
		query.NameStartsWith == "" && query.NameStartsWithOrGreater == "" && query.NameLessThan == "" &&
		query.ArtistStartsWithOrGreater == "" && query.AlbumArtistStartsWithOrGreater == "" &&
		query.HasOverview == nil && query.HasSubtitles == nil && query.IsHD == nil &&
		query.Is4K == nil && query.GobyAggregateVideoFilters == nil
}

func isCollectionOnlyItemTypes(types []string) bool {
	if len(types) == 0 {
		return false
	}
	for _, kind := range types {
		if kind != PlaylistKind && kind != BoxSetKind {
			return false
		}
	}
	return true
}

func itemTypesExcludeCollections(types []string) bool {
	if len(types) == 0 {
		return false
	}
	for _, kind := range types {
		if kind == PlaylistKind || kind == BoxSetKind {
			return false
		}
	}
	return true
}

// QueryItems applies the current user policy before counting or paging items.
func (s *Store) QueryItems(ctx context.Context, query Query) (ItemResult, error) {
	return s.queryCatalogItems(ctx, query, query.Resumable && strings.TrimSpace(query.SortBy) == "", true, false)
}

// CountQueryItems applies the same validation, subject policy and filters as QueryItems,
// returning an empty Items slice without reading a page or its attachments.
// This explicit operation leaves QueryItems' default zero-limit paging unchanged.
func (s *Store) CountQueryItems(ctx context.Context, query Query) (ItemResult, error) {
	return s.queryCatalogItems(ctx, query, query.Resumable && strings.TrimSpace(query.SortBy) == "", true, true)
}

func (s *Store) queryItems(ctx context.Context, query Query, resumeOrder bool) (ItemResult, error) {
	return s.queryCatalogItems(ctx, query, resumeOrder, false, false)
}

func (s *Store) queryCatalogItems(ctx context.Context, query Query, resumeOrder, explicitExtras, countOnly bool) (ItemResult, error) {
	collectionSortExplicit := strings.TrimSpace(query.SortBy) != ""
	query, err := normalizeItemQuery(query)
	if err != nil {
		return ItemResult{}, err
	}
	if result, handled, err := s.tryQueryItemsSingleQuery(ctx, query, resumeOrder, explicitExtras && len(query.Ids) != 0, countOnly); handled {
		return result, err
	}
	tx, access, err := s.beginSubjectRead(ctx, Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID})
	if err != nil {
		return ItemResult{}, err
	}
	defer tx.Rollback(ctx)
	if err := collectionAdministrator(ctx).check(ctx, tx, false); err != nil {
		return ItemResult{}, err
	}

	if !access.noCollections && query.ParentID != "" {
		collectionQuery := query
		if !collectionSortExplicit {
			collectionQuery.SortBy = ""
		}
		if result, handled, err := queryCollectionItems(ctx, tx, collectionQuery, access, countOnly, usePoolCachedStatement(s.pool)); handled || err != nil {
			if err != nil {
				return ItemResult{}, err
			}
			if err := tx.Commit(ctx); err != nil {
				return ItemResult{}, fmt.Errorf("complete collection item query: %w", err)
			}
			return result, nil
		}
	}

	parentLibraryID, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
	if err != nil {
		return ItemResult{}, err
	}

	// Known extra IDs are a direct selection on the Items endpoint, not an
	// ordinary-browse switch. Resume and other catalog consumers retain their
	// existing visibility even when their own filters contain explicit IDs.
	query.expectedEpisodePopulation = explicitExtras && !query.Resumable && includesExpectedEpisodes(query)
	explicitExtras = explicitExtras && len(query.Ids) != 0
	queryAccess := access
	if !explicitExtras && itemTypesExcludeCollections(query.IncludeItemTypes) {
		queryAccess = access.withoutCollections()
	}
	prefix, filter, args := itemQuerySQLWithExtraIDs(query, queryAccess, parentLibraryID, explicitExtras)
	var policyParams *policySQLParameters
	if queryAccess.hasShareableParameterizedPolicySQL() && !queryAccess.administrator && !queryAccess.noCollections {
		policyParams = &policySQLParameters{
			positions: map[string]string{"user": "$1::text"},
		}
	}
	population, columns := "items", queryAccess.scopeSQLWithParameters(itemQueryColumns(query), policyParams)
	if query.expectedEpisodePopulation {
		prefix = appendItemQueryCTE(prefix, `discovery_items AS (
			SELECT physical.*, NULL::jsonb AS expected_episode FROM items physical
			UNION ALL `+expectedEpisodeItemsSQL(queryAccess)+`)`)
		population, columns = "discovery_items", columns+", i.expected_episode"
	}
	cacheStmt := usePoolCachedStatement(s.pool)
	cacheQuery := cacheStmt && queryAccess.hasShareableParameterizedPolicySQL() && queryHasCacheableShape(query)
	result := ItemResult{Items: make([]Item, 0)}
	selectiveUserOrCollectionFilter := query.SearchTerm != "" || query.Resumable || len(query.ListItemIds) != 0 ||
		hasEntityFilters(query) || (query.IsFavorite != nil && *query.IsFavorite) ||
		(query.IsFavoriteOrLikes != nil && *query.IsFavoriteOrLikes) || query.Likes != nil ||
		isCollectionOnlyItemTypes(query.IncludeItemTypes)
	combinedSearchCount := !countOnly && selectiveUserOrCollectionFilter && population == "items" &&
		!query.expectedEpisodePopulation && len(query.Ids) == 0
	countArgLen := len(args)
	if !combinedSearchCount {
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM "+population+" i WHERE "+filter,
			args...).Scan(&result.TotalRecordCount); err != nil {
			return ItemResult{}, fmt.Errorf("count library items: %w", err)
		}
		if countOnly {
			if err := tx.Commit(ctx); err != nil {
				return ItemResult{}, fmt.Errorf("complete item count: %w", err)
			}
			return result, nil
		}
	}
	userOrderParameter := 0
	if itemSortUsesUserData(query.SortBy) {
		args = append(args, query.UserID)
		userOrderParameter = len(args)
	}
	useDisplayOrder := seriesDisplayOrderBrowseQuery(query)
	if useDisplayOrder {
		var hasCustomOrder bool
		if err := txQueryRowCached(ctx, tx, cacheStmt, `SELECT EXISTS (
			SELECT 1 FROM series_display_orders d
			WHERE d.display_order IN ('Dvd','Absolute')
			  AND (d.series_id = $1 OR d.series_id = (SELECT p.parent_id FROM items p WHERE p.id = $1))
		)`, query.ParentID).Scan(&hasCustomOrder); err != nil {
			return ItemResult{}, fmt.Errorf("check series display order: %w", err)
		}
		useDisplayOrder = hasCustomOrder
	}
	order := itemOrderSQLWithDisplayOrder(query, userOrderParameter, useDisplayOrder)
	if resumeOrder {
		args = append(args, query.UserID)
		order = fmt.Sprintf(`(SELECT user_data.last_played_at FROM user_item_data user_data
			WHERE user_data.user_id = $%d::text AND user_data.item_id = i.id) DESC NULLS LAST, i.id ASC`, len(args))
	}
	args = append(args, query.Limit, query.StartIndex)
	pagination := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	var statement string
	if combinedSearchCount {
		statement = itemPageQuerySQLWithCount(prefix, columns, filter, queryAccess.scopeSQLWithParameters(order, policyParams), pagination)
	} else {
		statement = itemPageQuerySQL(query, prefix, population, columns, filter, queryAccess.scopeSQLWithParameters(order, policyParams), pagination)
	}
	rows, err := txQueryCached(ctx, tx, cacheQuery, statement, args...)
	if err != nil {
		return ItemResult{}, fmt.Errorf("query library items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var expected []byte
		var totalCount int
		var additional []any
		if query.expectedEpisodePopulation {
			additional = []any{&expected}
		} else if combinedSearchCount {
			additional = []any{&totalCount}
		}
		item, err := s.scanItem(rows, additional...)
		if err != nil {
			return ItemResult{}, fmt.Errorf("scan library item: %w", err)
		}
		if combinedSearchCount {
			result.TotalRecordCount = totalCount
		}
		if len(expected) != 0 {
			if err := json.Unmarshal(expected, &item.ExpectedEpisode); err != nil {
				return ItemResult{}, fmt.Errorf("decode expected episode projection: %w", err)
			}
		}
		item.CanPlay = access.canPlay && item.ExpectedEpisode == nil
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return ItemResult{}, fmt.Errorf("read library items: %w", err)
	}
	rows.Close()
	if combinedSearchCount && len(result.Items) == 0 && query.StartIndex > 0 {
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*) FROM "+population+" i WHERE "+filter,
			args[:countArgLen]...).Scan(&result.TotalRecordCount); err != nil {
			return ItemResult{}, fmt.Errorf("count library items: %w", err)
		}
	}
	deriveCollectionsWithInfo := !query.Projection.UserDataDisabled && query.UserID != ""
	if !query.Projection.UserDataDisabled {
		if err := s.attachUserDataForQuery(ctx, tx, cacheStmt, deriveCollectionsWithInfo, query.UserID, result.Items, queryAccess); err != nil {
			return ItemResult{}, err
		}
	}
	if !query.Projection.SubtitlesDisabled {
		if err := attachCatalogSubtitles(ctx, tx, cacheStmt, result.Items); err != nil {
			return ItemResult{}, err
		}
	}
	if explicitExtras {
		if err := attachExtraItemAttributes(ctx, tx, result.Items, access); err != nil {
			return ItemResult{}, err
		}
	}
	if err := attachCollectionInfoAndUserData(ctx, tx, cacheStmt, query.UserID, access, result.Items, query.Projection.CollectionSharesDisabled, deriveCollectionsWithInfo); err != nil {
		return ItemResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemResult{}, fmt.Errorf("complete item query: %w", err)
	}
	return result, nil
}

// GetItem returns the same error for missing and unauthorized item identifiers.
func (s *Store) GetItem(ctx context.Context, userID, id string) (Item, error) {
	return s.GetItemFor(ctx, Subject{UserID: userID}, id)
}

// GetItemFor reads a catalog item using the credential's independent authority.
func (s *Store) GetItemFor(ctx context.Context, subject Subject, id string) (Item, error) {
	return s.GetItemProjectionFor(ctx, subject, id, QueryProjection{})
}

// GetItemProjectionFor keeps direct-item authority and all catalog fields while
// allowing response callers to suppress explicitly unrequested attachments.
func (s *Store) GetItemProjectionFor(ctx context.Context, subject Subject, id string, projection QueryProjection) (Item, error) {
	if strings.TrimSpace(id) == "" || strings.ContainsRune(id, '\x00') {
		return Item{}, ErrInvalidInput
	}
	if s == nil {
		return Item{}, ErrUnavailable
	}
	return s.getItemForOnPool(ctx, subject, id, s.pool, projection)
}

// GetItemDetailFor loads an item projection and, when the authenticated actor
// matches subject on the single-query ordinary-media fast path without content
// deletion permissions, computes ItemCapabilities in the same atomic read-only
// statement to avoid a second ItemCapabilitiesFor database round-trip. A nil
// capability pointer signals the caller to fall back to ItemCapabilitiesFor.
func (s *Store) GetItemDetailFor(ctx context.Context, actor identity.Principal, subject Subject, id string, projection QueryProjection) (Item, *ItemCapabilities, error) {
	if strings.TrimSpace(id) == "" || strings.ContainsRune(id, '\x00') {
		return Item{}, nil, ErrInvalidInput
	}
	if s == nil {
		return Item{}, nil, ErrUnavailable
	}
	if !actor.IsApplicationKey() && subject.ApplicationCredentialID == "" &&
		actor.User.ID == subject.UserID &&
		(actor.Kind == "emby" || actor.Kind == "admin") &&
		actor.ApplicationKeyID == 0 && actor.ClientSessionID == "" &&
		metadataIdentifier(actor.SessionID) {
		if item, caps, handled, err := s.getItemSingleQueryWithCapsOnPool(ctx, actor, subject, id, s.pool, projection); handled {
			return item, caps, err
		}
	}
	item, err := s.getItemForOnPool(ctx, subject, id, s.pool, projection)
	return item, nil, err
}

var (
	getItemSingleQuerySQL                   = buildGetItemSingleQuerySQL(true, false)
	getItemSingleQueryNoUserDataSQL         = buildGetItemSingleQuerySQL(false, false)
	getItemSingleQueryWithCapsSQL           = buildGetItemSingleQuerySQL(true, true)
	getItemSingleQueryNoUserDataWithCapsSQL = buildGetItemSingleQuerySQL(false, true)
)

func buildGetItemSingleQuerySQL(includeUserData, includeCapabilities bool) string {
	userDataSelect := `0::bigint AS ud_pos, 0::integer AS ud_plays, false AS ud_fav, false AS ud_played,
		NULL::timestamptz AS ud_last_played, NULL::double precision AS ud_rating, NULL::boolean AS ud_likes, false AS ud_hide_resume`
	userDataJoin := ""
	if includeUserData {
		userDataSelect = `d.playback_position_ticks AS ud_pos,
		d.play_count AS ud_plays,
		d.is_favorite AS ud_fav,
		d.played AS ud_played,
		d.last_played_at AS ud_last_played,
		d.rating AS ud_rating,
		d.likes AS ud_likes,
		d.hide_from_resume AS ud_hide_resume`
		userDataJoin = `
	LEFT JOIN user_item_data d ON d.user_id = $1 AND d.item_id = i.id`
	}
	actorSelect := `u.is_administrator, u.is_disabled, u.policy`
	actorJoin := ``
	capOuterSelect := ``
	capLateralSelect := ``
	capLateralJoin := ``
	if includeCapabilities {
		actorSelect = `u.is_administrator, u.is_disabled, u.policy,
		s.id IS NOT NULL AS has_session,
		COALESCE(s.revoked_at IS NULL AND s.expires_at > clock_timestamp(), false) AS session_live,
		COALESCE(s.device_id, '') AS device_id,
		clock_timestamp() AS db_now`
		actorJoin = `
	LEFT JOIN sessions s ON s.id = $3 AND s.user_id = u.id AND s.kind = $4`
		capOuterSelect = `,
	a.has_session, a.session_live, a.device_id, a.db_now,
	COALESCE(p.cap_rel_path, ''), COALESCE(p.cap_file_id, ''), COALESCE(p.cap_file_size, 0), p.cap_modified_at,
	COALESCE(p.cap_root_id, ''), COALESCE(p.cap_root_lib_id, ''), COALESCE(p.cap_root_path, ''),
	COALESCE(p.cap_root_allowed, ''), COALESCE(p.cap_root_rel, ''),
	COALESCE(p.cap_del_pending, false), COALESCE(p.cap_publishing, false)`
		capLateralSelect = `,
		COALESCE(i.relative_path, '') AS cap_rel_path,
		COALESCE(i.file_identity, '') AS cap_file_id,
		COALESCE(i.file_size, 0) AS cap_file_size,
		i.modified_at AS cap_modified_at,
		COALESCE(r.id, '') AS cap_root_id,
		COALESCE(r.library_id, '') AS cap_root_lib_id,
		COALESCE(r.path, '') AS cap_root_path,
		COALESCE(r.allowed_path, '') AS cap_root_allowed,
		COALESCE(r.relative_path, '') AS cap_root_rel,
		EXISTS(SELECT 1 FROM media_deletion_operations operation WHERE operation.item_id = i.id) AS cap_del_pending,
		EXISTS(SELECT 1 FROM media_operations publication WHERE publication.source_item_id = i.id
			AND publication.publication_phase IN ('prepared', 'catalog_committed')) AS cap_publishing`
		capLateralJoin = `
	LEFT JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id`
	}
	return `WITH actor AS (
	SELECT ` + actorSelect + ` FROM users u` + actorJoin + ` WHERE u.id = $1
),
target AS (
	SELECT i.*,
		(` + ordinaryItemSQL("i") + `) AS is_ordinary,
		EXISTS(SELECT 1 FROM item_extra_resources e WHERE e.owner_item_id=i.id AND e.kind='trailer' AND e.active) AS has_active_trailer,
		(CASE WHEN NOT i.is_folder AND i.media IS NOT NULL THEN (
			EXISTS(SELECT 1 FROM item_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
			OR EXISTS(SELECT 1 FROM item_owned_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
			OR EXISTS(SELECT 1 FROM item_bitmap_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
		) ELSE false END) AS has_any_subtitle
	FROM items i WHERE i.id = $2
),
eligible AS (
	SELECT i.* FROM target i
	WHERE NOT i.is_folder
		AND i.type IN ('Movie', 'Episode', 'Video')
		AND i.library_id <> ` + policySQLString(collectionLibraryID) + `
		AND i.is_ordinary
		AND NOT i.has_active_trailer
		AND NOT i.has_any_subtitle
)
SELECT
	a.is_administrator, a.is_disabled, a.policy,
	EXISTS(SELECT 1 FROM target) AS item_exists,
	EXISTS(SELECT 1 FROM eligible) AS item_eligible,
	COALESCE(p.id, ''), COALESCE(p.library_id, ''), COALESCE(p.parent_id, ''), COALESCE(p.name, ''),
	COALESCE(p.sort_name, ''), COALESCE(p.type, ''), COALESCE(p.path, ''), COALESCE(p.overview, ''),
	COALESCE(p.is_folder, false), COALESCE(p.index_number, 0), COALESCE(p.parent_index_number, 0), COALESCE(p.created_at, 'epoch'::timestamptz),
	p.media, p.metadata, COALESCE(p.entities, '{}'::jsonb), p.child_count, p.album, p.tv_parents, p.intro, p.credits,
	COALESCE(p.analysis_rev, ''), COALESCE(p.has_intro, false), COALESCE(p.has_credits, false),
	COALESCE(p.ud_pos, 0), COALESCE(p.ud_plays, 0), COALESCE(p.ud_fav, false), COALESCE(p.ud_played, false),
	p.ud_last_played, p.ud_rating, p.ud_likes, COALESCE(p.ud_hide_resume, false)` + capOuterSelect + `
FROM actor a
LEFT JOIN LATERAL (
	SELECT i.id, i.library_id, COALESCE(i.parent_id, '') AS parent_id, i.name,
		i.sort_name, i.type, i.path, i.overview, i.is_folder, i.index_number,
		i.parent_index_number, i.created_at, i.media,
		` + itemMetadataColumn + ` AS metadata,
		` + itemEntitiesColumn + ` AS entities,
		NULL::bigint AS child_count,
		NULL::jsonb AS album,
		` + itemTVParentsColumn + ` AS tv_parents,
		` + itemIntroColumn + ` AS intro,
		` + itemCreditsColumn + ` AS credits,
		CASE WHEN i.type IN ('Movie','Episode') AND jsonb_typeof(i.media)='object' THEN ` + introSourceRevisionSQL + ` ELSE '' END AS analysis_rev,
		CASE WHEN i.type='Episode' AND jsonb_typeof(i.media)='object' THEN EXISTS(SELECT 1 FROM analysis_detections ad WHERE ad.item_id=i.id AND ad.auto_published) ELSE false END AS has_intro,
		CASE WHEN i.type IN ('Movie','Episode') AND jsonb_typeof(i.media)='object' THEN EXISTS(SELECT 1 FROM analysis_credits_detections acd WHERE acd.item_id=i.id AND acd.auto_published) ELSE false END AS has_credits,
		` + userDataSelect + capLateralSelect + `
	FROM eligible i` + userDataJoin + capLateralJoin + `
) p ON true`
}

func (s *Store) getItemSingleQueryOnPool(ctx context.Context, subject Subject, id string, pool *pgxpool.Pool, projection QueryProjection) (Item, bool, error) {
	item, _, handled, err := s.getItemSingleQueryInternal(ctx, nil, subject, id, pool, projection)
	return item, handled, err
}

func (s *Store) getItemSingleQueryWithCapsOnPool(ctx context.Context, actor identity.Principal, subject Subject, id string, pool *pgxpool.Pool, projection QueryProjection) (Item, *ItemCapabilities, bool, error) {
	return s.getItemSingleQueryInternal(ctx, &actor, subject, id, pool, projection)
}

func (s *Store) getItemSingleQueryInternal(ctx context.Context, actor *identity.Principal, subject Subject, id string, pool *pgxpool.Pool, projection QueryProjection) (Item, *ItemCapabilities, bool, error) {
	if s == nil || pool == nil || subject.ApplicationCredentialID != "" || !validSubject(subject) || IsExpectedEpisodeID(id) {
		return Item{}, nil, false, nil
	}
	withCaps := actor != nil
	var (
		administrator, disabled, itemExists, itemEligible bool
		policyRaw                                         []byte
		item                                              Item
		encoded, encodedMetadata, encodedEntities         []byte
		encodedAlbum, encodedTVParents                    []byte
		encodedIntro, encodedCredits                      []byte
		analysisSourceRevision                            string
		hasDetectedIntro, hasDetectedCredits              bool
		ud                                                UserData

		capHasSession, capSessionLive     bool
		capDeviceID                       string
		capDBNow                          time.Time
		capRelPath, capFileID             string
		capFileSize                       int64
		capModified                       *time.Time
		capRoot                           libraryRoot
		capDeletionPending, capPublishing bool
	)
	var querySQL string
	var queryArgs []any
	if withCaps {
		querySQL = getItemSingleQueryWithCapsSQL
		if projection.UserDataDisabled {
			querySQL = getItemSingleQueryNoUserDataWithCapsSQL
		}
		queryArgs = []any{subject.UserID, id, actor.SessionID, actor.Kind}
	} else {
		querySQL = getItemSingleQuerySQL
		if projection.UserDataDisabled {
			querySQL = getItemSingleQueryNoUserDataSQL
		}
		queryArgs = []any{subject.UserID, id}
	}
	scanDest := []any{
		&administrator, &disabled, &policyRaw, &itemExists, &itemEligible,
		&item.ID, &item.LibraryID, &item.ParentID, &item.Name,
		&item.SortName, &item.Type, &item.Path, &item.Overview,
		&item.IsFolder, &item.IndexNumber, &item.ParentIndexNumber, &item.CreatedAt,
		&encoded, &encodedMetadata, &encodedEntities, &item.ChildCount, &encodedAlbum, &encodedTVParents, &encodedIntro, &encodedCredits,
		&analysisSourceRevision, &hasDetectedIntro, &hasDetectedCredits,
		&ud.PlaybackPositionTicks, &ud.PlayCount, &ud.IsFavorite, &ud.Played,
		&ud.LastPlayedDate, &ud.Rating, &ud.Likes, &ud.HideFromResume,
	}
	if withCaps {
		scanDest = append(scanDest,
			&capHasSession, &capSessionLive, &capDeviceID, &capDBNow,
			&capRelPath, &capFileID, &capFileSize, &capModified,
			&capRoot.id, &capRoot.libraryID, &capRoot.path, &capRoot.allowedPath, &capRoot.relativePath,
			&capDeletionPending, &capPublishing,
		)
	}
	err := poolQueryRowCached(ctx, pool, querySQL, queryArgs...).Scan(scanDest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, nil, true, ErrForbidden
	}
	if err != nil {
		return Item{}, nil, true, fmt.Errorf("read library item: %w", err)
	}
	if disabled {
		return Item{}, nil, true, ErrForbidden
	}
	policy, lockedOut, err := identity.ParseRuntimePolicyWithLockout(policyRaw)
	if err != nil {
		return Item{}, nil, true, err
	}
	access := libraryAccessFromPolicy(policy)
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.hasUnrestrictedContentPolicy() {
		return Item{}, nil, false, nil
	}
	if !itemExists {
		return Item{}, nil, true, ErrNotFound
	}
	if !itemEligible {
		return Item{}, nil, false, nil
	}
	if !access.all && !slices.Contains(access.folders, item.LibraryID) {
		return Item{}, nil, true, ErrNotFound
	}
	if len(encoded) != 0 && string(encoded) != "null" {
		decoded, err := s.decodeMediaInfo(encoded)
		if err != nil {
			return Item{}, nil, true, fmt.Errorf("decode item media: %w", err)
		}
		item.Media = decoded
	}
	if len(encodedMetadata) != 0 {
		if err := json.Unmarshal(encodedMetadata, &item.Metadata); err != nil {
			return Item{}, nil, true, fmt.Errorf("decode item local metadata: %w", err)
		}
	}
	if err := json.Unmarshal(encodedEntities, &item.Entities); err != nil {
		return Item{}, nil, true, fmt.Errorf("decode item entities: %w", err)
	}
	if len(encodedTVParents) != 0 {
		var parents struct {
			Series, Season *TVParentRef
		}
		if err := json.Unmarshal(encodedTVParents, &parents); err != nil {
			return Item{}, nil, true, fmt.Errorf("decode item television parents: %w", err)
		}
		item.Series, item.Season = parents.Series, parents.Season
	}
	if err := projectItemIntro(&item, encodedIntro); err != nil {
		return Item{}, nil, true, err
	}
	if err := projectItemCredits(&item, encodedCredits); err != nil {
		return Item{}, nil, true, err
	}
	item.CanPlay = access.canPlay
	item.AnalysisSourceRevision = analysisSourceRevision
	item.AnalysisProjectionChecked = analysisSourceRevision != ""
	item.HasDetectedIntro = hasDetectedIntro
	item.HasDetectedCredits = hasDetectedCredits
	item.Subtitles = []Subtitle{}
	item.BitmapSubtitles = []BitmapSubtitle{}
	item.bitmapSubtitleFacts = []storedBitmapSubtitle{}
	if !projection.UserDataDisabled && subject.UserID != "" && supportsUserData(item.Type) {
		ud.ItemID = item.ID
		if ud.LastPlayedDate != nil {
			utc := ud.LastPlayedDate.UTC()
			ud.LastPlayedDate = &utc
		}
		item.UserData = &ud
	}
	var caps *ItemCapabilities
	if withCaps && len(policyRaw) <= identity.MaxManagedPolicyBytes &&
		!policy.EnableContentDeletion && len(policy.EnableContentDeletionFromFolders) == 0 &&
		capHasSession && capSessionLive && !lockedOut &&
		(actor.Kind != "admin" || administrator) &&
		(actor.Kind != "emby" || (policy.AllowsDevice(capDeviceID) && policy.AllowsAccessAt(capDBNow) && (policy.EnableRemoteAccess || identity.IsLocalPeer(actor.PeerIP)))) {
		computed := ItemCapabilities{}
		if item.Media != nil && len(item.Media.Streams) > 0 &&
			item.Media.ProbeVersion >= media.CurrentProbeVersion && item.Media.FileChangeTimeNs > 0 &&
			capModified != nil && !capModified.IsZero() && capFileID != "" && capFileSize > 0 {
			source := indexedMediaSource{
				mediaFile:    MediaFile{Item: item, Size: capFileSize},
				root:         capRoot,
				relativePath: capRelPath,
				identity:     capFileID,
			}
			if validateMediaSource(source) == nil {
				canDownloadPolicy := policy.EnableContentDownloading && policy.AllowsFeature(identity.FeatureDownloads)
				computed.CanDownload = !capDeletionPending && !capPublishing && canDownloadPolicy
			}
		}
		caps = &computed
	}
	return item, caps, true, nil
}

var validateShowScopeSingleQuerySQL = `SELECT
	u.is_administrator, u.is_disabled, u.policy,
	(s.id IS NOT NULL), COALESCE(s.id, ''), COALESCE(s.library_id, ''), COALESCE(s.type, ''),
	(s.id IS NOT NULL AND (
		s.library_id = ` + policySQLString(collectionLibraryID) + `
		OR NOT (` + directItemSQL("s") + `)
		OR EXISTS(SELECT 1 FROM item_extra_resources e WHERE e.resource_item_id=s.id AND e.active)
		OR EXISTS(SELECT 1 FROM item_theme_resources t WHERE t.resource_item_id=s.id AND t.active)
	)),
	(se.id IS NOT NULL), COALESCE(se.id, ''), COALESCE(se.library_id, ''), COALESCE(se.type, ''), COALESCE(se.parent_id, ''), COALESCE(se.index_number, 0),
	(se.id IS NOT NULL AND (
		se.library_id = ` + policySQLString(collectionLibraryID) + `
		OR NOT (` + directItemSQL("se") + `)
		OR EXISTS(SELECT 1 FROM item_extra_resources e WHERE e.resource_item_id=se.id AND e.active)
		OR EXISTS(SELECT 1 FROM item_theme_resources t WHERE t.resource_item_id=se.id AND t.active)
	))
FROM users u
LEFT JOIN items s ON s.id = $2
LEFT JOIN items se ON $3 <> '' AND se.id = $3
WHERE u.id = $1`

// ValidateShowScopeFor authorizes a Series (and optional Season) parent scope
// for /Shows/{Id}/Seasons and /Shows/{Id}/Episodes in one flat cached PK lookup
// for unrestricted users, falling back to GetItemProjectionFor whenever
// policy filters, collections, application keys, or auxiliary items apply.
func (s *Store) ValidateShowScopeFor(ctx context.Context, subject Subject, seriesID, seasonID string) (Item, Item, error) {
	if strings.TrimSpace(seriesID) == "" || strings.ContainsRune(seriesID, '\x00') ||
		(seasonID != "" && (strings.TrimSpace(seasonID) == "" || strings.ContainsRune(seasonID, '\x00'))) {
		return Item{}, Item{}, ErrInvalidInput
	}
	fallback := func() (Item, Item, error) {
		minimal := QueryProjection{
			ImagesDisabled:    true,
			UserDataDisabled:  true,
			EntitiesDisabled:  true,
			MarkersDisabled:   true,
			SubtitlesDisabled: true,
			MediaSummaryOnly:  true,
		}
		series, err := s.GetItemProjectionFor(ctx, subject, seriesID, minimal)
		if err != nil {
			return Item{}, Item{}, err
		}
		if seasonID == "" {
			return series, Item{}, nil
		}
		season, err := s.GetItemProjectionFor(ctx, subject, seasonID, minimal)
		if err != nil {
			return series, Item{}, err
		}
		return series, season, nil
	}
	if s == nil || s.pool == nil || subject.ApplicationCredentialID != "" || !validSubject(subject) ||
		IsExpectedEpisodeID(seriesID) || (seasonID != "" && IsExpectedEpisodeID(seasonID)) {
		return fallback()
	}
	var (
		administrator, disabled           bool
		policyRaw                         []byte
		sFound, sFallback                 bool
		sID, sLibID, sType                string
		seFound, seFallback               bool
		seID, seLibID, seType, seParentID string
		seIndex                           int
	)
	err := poolQueryRowCached(ctx, s.pool, validateShowScopeSingleQuerySQL, subject.UserID, seriesID, seasonID).Scan(
		&administrator, &disabled, &policyRaw,
		&sFound, &sID, &sLibID, &sType, &sFallback,
		&seFound, &seID, &seLibID, &seType, &seParentID, &seIndex, &seFallback,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, Item{}, ErrForbidden
	}
	if err != nil {
		return fallback()
	}
	if disabled {
		return Item{}, Item{}, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return fallback()
	}
	if administrator {
		access.all = true
	}
	if !access.hasUnrestrictedContentPolicy() {
		return fallback()
	}
	if sFallback || seFallback {
		return fallback()
	}
	if !sFound || (!access.all && !slices.Contains(access.folders, sLibID)) {
		return Item{}, Item{}, ErrNotFound
	}
	series := Item{ID: sID, LibraryID: sLibID, Type: sType}
	if seasonID == "" {
		return series, Item{}, nil
	}
	if !seFound || (!access.all && !slices.Contains(access.folders, seLibID)) {
		return series, Item{}, ErrNotFound
	}
	season := Item{ID: seID, LibraryID: seLibID, Type: seType, ParentID: seParentID, IndexNumber: seIndex}
	return series, season, nil
}

func (s *Store) getItemForOnPool(ctx context.Context, subject Subject, id string, pool *pgxpool.Pool, projections ...QueryProjection) (Item, error) {
	if strings.TrimSpace(id) == "" || strings.ContainsRune(id, '\x00') {
		return Item{}, ErrInvalidInput
	}
	projection := QueryProjection{}
	if len(projections) != 0 {
		projection = projections[0]
	}
	if item, handled, err := s.getItemSingleQueryOnPool(ctx, subject, id, pool, projection); handled {
		return item, err
	}
	tx, access, err := s.beginSubjectReadOnPool(ctx, subject, pool)
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback(ctx)
	if IsExpectedEpisodeID(id) {
		item, err := readExpectedEpisode(ctx, tx, access, id)
		if err != nil {
			return Item{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return Item{}, fmt.Errorf("complete expected episode read: %w", err)
		}
		return item, nil
	}
	var itemType string
	var isFolder, hasActiveExtra, hasActiveTheme bool
	if err := tx.QueryRow(ctx, `SELECT i.type, i.is_folder,
		EXISTS(SELECT 1 FROM item_extra_resources e WHERE e.resource_item_id=i.id AND e.active),
		EXISTS(SELECT 1 FROM item_theme_resources t WHERE t.resource_item_id=i.id AND t.active)
		FROM items i WHERE i.id = $1`, id).Scan(&itemType, &isFolder, &hasActiveExtra, &hasActiveTheme); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Item{}, ErrNotFound
		}
		return Item{}, fmt.Errorf("probe library item: %w", err)
	}
	folders := access.folders
	if folders == nil {
		folders = []string{}
	}
	parameters := &policySQLParameters{
		arguments: []any{id, access.all, folders},
		positions: map[string]string{"folders": "$3::text[]"},
	}
	columns := access.scopeSQLWithParameters(itemColumnsForItem(itemType, isFolder), parameters)
	direct := access.directSQLForResources("i", hasActiveExtra, hasActiveTheme, parameters)
	var analysisSourceRevision string
	var hasDetectedIntro, hasDetectedCredits, hasActiveTrailer, hasAnySubtitle bool
	item, err := s.scanItem(tx.QueryRow(ctx, "SELECT "+columns+`,
		CASE WHEN i.type IN ('Movie','Episode') AND NOT i.is_folder AND jsonb_typeof(i.media)='object' THEN `+introSourceRevisionSQL+` ELSE '' END,
		CASE WHEN i.type='Episode' AND NOT i.is_folder AND jsonb_typeof(i.media)='object' THEN EXISTS(SELECT 1 FROM analysis_detections ad WHERE ad.item_id=i.id AND ad.auto_published) ELSE false END,
		CASE WHEN i.type IN ('Movie','Episode') AND NOT i.is_folder AND jsonb_typeof(i.media)='object' THEN EXISTS(SELECT 1 FROM analysis_credits_detections acd WHERE acd.item_id=i.id AND acd.auto_published) ELSE false END,
		EXISTS(SELECT 1 FROM item_extra_resources e WHERE e.owner_item_id=i.id AND e.kind='trailer' AND e.active),
		CASE WHEN NOT i.is_folder AND i.media IS NOT NULL THEN (
			EXISTS(SELECT 1 FROM item_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
			OR EXISTS(SELECT 1 FROM item_owned_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
			OR EXISTS(SELECT 1 FROM item_bitmap_subtitles s WHERE s.item_id=i.id AND s.root_id=i.root_id AND s.active)
		) ELSE false END
		FROM items i
		WHERE i.id = $1 AND ($2::boolean OR i.library_id = ANY($3::text[]) OR i.library_id = `+policySQLString(collectionLibraryID)+`) AND `+direct,
		parameters.arguments...), &analysisSourceRevision, &hasDetectedIntro, &hasDetectedCredits, &hasActiveTrailer, &hasAnySubtitle)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("read library item: %w", err)
	}
	item.CanPlay = access.canPlay
	item.AnalysisSourceRevision = analysisSourceRevision
	item.AnalysisProjectionChecked = analysisSourceRevision != ""
	item.HasDetectedIntro = hasDetectedIntro
	item.HasDetectedCredits = hasDetectedCredits
	item.Subtitles = []Subtitle{}
	item.BitmapSubtitles = []BitmapSubtitle{}
	item.bitmapSubtitleFacts = []storedBitmapSubtitle{}
	items := []Item{item}
	if hasActiveTheme {
		if err := attachThemeItemAttributes(ctx, tx, items, access); err != nil {
			return Item{}, err
		}
	}
	if hasActiveExtra {
		if err := attachExtraItemAttributes(ctx, tx, items, access); err != nil {
			return Item{}, err
		}
	} else if hasActiveTrailer {
		if err := attachExtraParentCounts(ctx, tx, items, map[string][]int{item.ID: {0}}, []string{item.ID}, access); err != nil {
			return Item{}, err
		}
	}
	if !projection.UserDataDisabled {
		if err := attachUserData(ctx, tx, subject.UserID, items, access); err != nil {
			return Item{}, err
		}
	}
	if hasAnySubtitle {
		if err := attachSubtitles(ctx, tx, items); err != nil {
			return Item{}, err
		}
	}
	if err := attachCollectionInfo(ctx, tx, access, items); err != nil {
		return Item{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Item{}, fmt.Errorf("complete item read: %w", err)
	}
	return items[0], nil
}

// GetItemsByIDFor projects only these explicitly supplied IDs in one current
// authorization snapshot. Missing or inaccessible IDs are omitted. This is an
// internal direct-read path for playback projections, not a browse switch.
func (s *Store) GetItemsByIDFor(ctx context.Context, subject Subject, ids []string) ([]Item, error) {
	return s.getItemsByIDFor(ctx, subject, ids, false)
}

// GetNowPlayingItemsByIDFor retains the direct-item visibility and presentation
// fields used by session DTOs without private seek indexes or unused user data.
// The default GetItemsByIDFor contract continues to return complete items.
func (s *Store) GetNowPlayingItemsByIDFor(ctx context.Context, subject Subject, ids []string) ([]Item, error) {
	return s.getItemsByIDFor(ctx, subject, ids, true)
}

func (s *Store) getItemsByIDFor(ctx context.Context, subject Subject, ids []string, nowPlaying bool) ([]Item, error) {
	if len(ids) > 1000 {
		return nil, ErrInvalidInput
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > 256 || !utf8.ValidString(id) || strings.ContainsRune(id, '\x00') || seen[id] {
			return nil, ErrInvalidInput
		}
		seen[id] = true
	}
	ids = append([]string{}, ids...)
	var (
		preAuth, preCat int64
		preStable       bool
	)
	if nowPlaying && len(ids) > 0 && subject.UserID != "" && subject.ApplicationCredentialID == "" {
		if _, cached, wantAuth, wantCat, ok := s.nowPlayingCache.lookupItemsCandidate(subject.UserID, ids); ok {
			if curAuth, curCat, epochOK := s.readCurrentAuthAndCatalogEpochs(ctx); epochOK && curAuth == wantAuth && curCat == wantCat {
				return cached, nil
			}
		}
		preAuth, preCat, preStable = s.readAuthAndCatalogFence(ctx)
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	columns := access.itemColumnsSQL()
	if nowPlaying {
		columns = projectBrowseMediaSQL(columns, QueryProjection{Browse: true})
	}
	rows, err := txQueryCached(ctx, tx, usePoolCachedStatement(s.pool), "SELECT "+columns+` FROM items i
		WHERE i.id = ANY($1::text[]) AND ($2::boolean OR i.library_id = ANY($3::text[]) OR i.library_id = `+policySQLString(collectionLibraryID)+`) AND `+access.directSQL("i")+`
		ORDER BY array_position($1::text[], i.id)`, ids, access.all, access.folders)
	if err != nil {
		return nil, fmt.Errorf("query direct item identities: %w", err)
	}
	defer rows.Close()
	items := make([]Item, 0, len(ids))
	for rows.Next() {
		item, err := s.scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan direct item: %w", err)
		}
		item.CanPlay = access.canPlay
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read direct item identities: %w", err)
	}
	rows.Close()
	if err := attachThemeItemAttributes(ctx, tx, items, access); err != nil {
		return nil, err
	}
	if err := attachExtraItemAttributes(ctx, tx, items, access); err != nil {
		return nil, err
	}
	if !nowPlaying {
		if err := attachUserData(ctx, tx, subject.UserID, items, access); err != nil {
			return nil, err
		}
	}
	if err := attachSubtitles(ctx, tx, items); err != nil {
		return nil, err
	}
	if err := attachCollectionInfo(ctx, tx, access, items); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("complete direct item identities: %w", err)
	}
	if nowPlaying && preStable && subject.UserID != "" && subject.ApplicationCredentialID == "" && isUnrestrictedAccess(access) {
		if postAuth, postCat, postStable := s.readAuthAndCatalogFence(ctx); postStable && postAuth == preAuth && postCat == preCat {
			s.nowPlayingCache.storeSubject(preAuth, subject.UserID, nowPlayingSubjectEntry{
				allFolders: access.all,
				canPlay:    access.canPlay,
				folders:    access.folders,
			})
			s.nowPlayingCache.storeItems(preCat, items)
		}
	}
	return items, nil
}

// ListUserLibraries returns only the libraries granted by the user's policy.
func (s *Store) ListUserLibraries(ctx context.Context, userID string) ([]Library, error) {
	return s.ListUserLibrariesFor(ctx, Subject{UserID: userID})
}

var listUserLibrariesSingleQuerySQL = `WITH actor AS (
	SELECT is_administrator, is_disabled, policy FROM users WHERE id = $1
),
libs AS (
	SELECT l.id, l.name, l.collection_type,
		COALESCE((SELECT array_agg(r.path ORDER BY r.path) FROM library_roots r
			WHERE r.library_id = l.id), '{}'::text[]) AS paths,
		to_char(l.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS created_at,
		CASE WHEN l.last_scan_at IS NOT NULL THEN to_char(l.last_scan_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') END AS last_scan_at,
		l.revision::text AS revision,
		l.options
	FROM libraries l
	WHERE l.id <> ` + policySQLString(collectionLibraryID) + `
	ORDER BY lower(l.name), l.id
)
SELECT a.is_administrator, a.is_disabled, a.policy,
	COALESCE((SELECT json_agg(row_to_json(libs)) FROM libs), '[]'::json)
FROM actor a`

type fastUserLibraryRow struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	CollectionType string          `json:"collection_type"`
	Paths          []string        `json:"paths"`
	CreatedAt      string          `json:"created_at"`
	LastScanAt     *string         `json:"last_scan_at"`
	Revision       string          `json:"revision"`
	Options        json.RawMessage `json:"options"`
}

func (s *Store) listUserLibrariesSingleQuery(ctx context.Context, subject Subject) ([]Library, bool, error) {
	if s == nil || s.pool == nil || subject.ApplicationCredentialID != "" || !validSubject(subject) {
		return nil, false, nil
	}
	var (
		administrator, disabled bool
		policyRaw, libsRaw      []byte
	)
	err := poolQueryRowCached(ctx, s.pool, listUserLibrariesSingleQuerySQL, subject.UserID).
		Scan(&administrator, &disabled, &policyRaw, &libsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true, ErrForbidden
	}
	if err != nil {
		return nil, true, fmt.Errorf("query user libraries: %w", err)
	}
	if disabled {
		return nil, true, ErrForbidden
	}
	access, err := parseLibraryPolicy(policyRaw)
	if err != nil {
		return nil, true, err
	}
	access.userID, access.administrator = subject.UserID, administrator
	if administrator {
		access.all = true
	}
	if !access.hasUnrestrictedContentPolicy() {
		return nil, false, nil
	}
	libraries := make([]Library, 0)
	if len(libsRaw) > 2 {
		var rows []fastUserLibraryRow
		if err := json.Unmarshal(libsRaw, &rows); err != nil {
			return nil, true, fmt.Errorf("decode user libraries: %w", err)
		}
		for _, row := range rows {
			if !access.all && !slices.Contains(access.folders, row.ID) {
				continue
			}
			createdAt, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
			if err != nil {
				return nil, true, fmt.Errorf("decode user library timestamp: %w", err)
			}
			var lastScanAt *time.Time
			if row.LastScanAt != nil && *row.LastScanAt != "" {
				parsed, err := time.Parse(time.RFC3339Nano, *row.LastScanAt)
				if err != nil {
					return nil, true, fmt.Errorf("decode user library scan timestamp: %w", err)
				}
				utc := parsed.UTC()
				lastScanAt = &utc
			}
			opts := &LibraryOptions{}
			if len(row.Options) != 0 {
				if err := json.Unmarshal(row.Options, opts); err != nil {
					return nil, true, fmt.Errorf("decode user library options: %w", err)
				}
			}
			paths := row.Paths
			if paths == nil {
				paths = []string{}
			}
			libraries = append(libraries, Library{
				ID:             row.ID,
				Name:           row.Name,
				CollectionType: row.CollectionType,
				Paths:          paths,
				CreatedAt:      createdAt.UTC(),
				LastScanAt:     lastScanAt,
				Revision:       row.Revision,
				Options:        opts,
			})
		}
	}
	return libraries, true, nil
}

// ListUserLibrariesFor applies target library policy when a user is selected.
func (s *Store) ListUserLibrariesFor(ctx context.Context, subject Subject) ([]Library, error) {
	if libraries, handled, err := s.listUserLibrariesSingleQuery(ctx, subject); handled {
		return libraries, err
	}
	tx, access, err := s.beginSubjectRead(ctx, subject)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	folders := access.folders
	if folders == nil {
		folders = []string{}
	}
	parameters := &policySQLParameters{
		arguments: []any{access.all, folders},
		positions: map[string]string{"folders": "$2::text[]"},
	}
	rows, err := tx.Query(ctx, "SELECT "+libraryColumns+` FROM libraries l
		WHERE ($1::boolean OR l.id = ANY($2::text[])) AND l.id <> `+policySQLString(collectionLibraryID)+`
		AND NOT EXISTS (SELECT 1 FROM items i WHERE i.id=l.id AND NOT `+access.itemPolicySQLWithParameters("i", parameters)+`) ORDER BY lower(l.name), l.id`,
		parameters.arguments...)
	if err != nil {
		return nil, fmt.Errorf("query user libraries: %w", err)
	}
	defer rows.Close()
	libraries := make([]Library, 0)
	for rows.Next() {
		library, err := scanLibrary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user library: %w", err)
		}
		libraries = append(libraries, library)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read user libraries: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("complete user library query: %w", err)
	}
	return libraries, nil
}

const beginUserReadSQL = `SELECT is_administrator, is_disabled, policy,
	NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)),
	NOT (EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)),
	NOT EXISTS(SELECT 1 FROM media_collections LIMIT 1)
	FROM users WHERE id = $1`

func (s *Store) beginUserReadOnPool(ctx context.Context, userID string, pool *pgxpool.Pool) (pgx.Tx, libraryAccess, error) {
	if strings.TrimSpace(userID) == "" || strings.ContainsRune(userID, '\x00') {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	if s == nil || pool == nil {
		return nil, libraryAccess{}, ErrUnavailable
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, libraryAccess{}, fmt.Errorf("begin authorized library read: %w", err)
	}
	var administrator, disabled, noThemes, noExtras, noCollections bool
	var policy []byte
	err = txQueryRowCached(ctx, tx, usePoolCachedStatement(pool), beginUserReadSQL, userID).
		Scan(&administrator, &disabled, &policy, &noThemes, &noExtras, &noCollections)
	if err != nil {
		tx.Rollback(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, libraryAccess{}, ErrForbidden
		}
		return nil, libraryAccess{}, fmt.Errorf("read library user policy: %w", err)
	}
	if disabled {
		tx.Rollback(ctx)
		return nil, libraryAccess{}, ErrForbidden
	}
	access, err := parseLibraryPolicy(policy)
	if err != nil {
		tx.Rollback(ctx)
		return nil, libraryAccess{}, err
	}
	access.userID, access.administrator = userID, administrator
	access.noThemes, access.noExtras, access.noCollections = noThemes, noExtras, noCollections
	if administrator {
		access.all = true
	}
	return tx, access, nil
}

func readQueryParent(ctx context.Context, tx pgx.Tx, parentID string, access libraryAccess) (string, error) {
	return readVisibleQueryParent(ctx, tx, parentID, access, access.directSQL("i"))
}

func readOrdinaryQueryParent(ctx context.Context, tx pgx.Tx, parentID string, access libraryAccess) (string, error) {
	return readVisibleQueryParent(ctx, tx, parentID, access, access.ordinarySQL("i"))
}

func readVisibleQueryParent(ctx context.Context, tx pgx.Tx, parentID string, access libraryAccess, visibility string) (string, error) {
	if parentID == "" {
		return "", nil
	}
	var libraryID string
	err := txQueryRowCached(ctx, tx, access.hasShareablePolicySQL(), `SELECT i.library_id FROM items i
		WHERE i.id = $1 AND ($2::boolean OR i.library_id = ANY($3::text[]) OR i.library_id = `+policySQLString(collectionLibraryID)+`) AND `+visibility,
		parentID, access.all, access.folders).Scan(&libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read query parent: %w", err)
	}
	return libraryID, nil
}

func normalizeItemQuery(query Query) (Query, error) {
	if !validSubject(Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID}) || query.StartIndex < 0 || query.Limit < 0 || query.Limit > 1000 {
		return Query{}, ErrInvalidInput
	}
	if query.UserID == "" && (query.IsPlayed != nil || query.IsFavorite != nil || query.IsFavoriteOrLikes != nil || query.Likes != nil || query.Resumable) {
		return Query{}, ErrInvalidInput
	}
	if query.ParentIndexNumber != nil && (*query.ParentIndexNumber < 0 || *query.ParentIndexNumber > 1<<31-1) {
		return Query{}, ErrInvalidInput
	}
	for _, value := range []string{query.UserID, query.ParentID, query.SearchTerm} {
		if strings.ContainsRune(value, '\x00') {
			return Query{}, ErrInvalidInput
		}
	}
	if query.Limit == 0 {
		query.Limit = 100
	}
	var err error
	query, err = normalizeItemSort(query)
	if err != nil {
		return Query{}, err
	}
	// Recognizing a catalog kind for filtering does not add its creation or
	// management workflow. Absent kinds still run the same authorized SQL query.
	types, err := normalizeQueryValues(query.IncludeItemTypes, map[string]string{
		"collectionfolder": "CollectionFolder", "folder": "Folder", "movie": "Movie",
		"series": "Series", "season": "Season", "episode": "Episode", "video": "Video",
		"audio": "Audio", "musicalbum": "MusicAlbum", "musicartist": "MusicArtist",
		"playlist": "Playlist", "boxset": "BoxSet", "musicvideo": "MusicVideo", "trailer": "Trailer",
	})
	if err != nil {
		return Query{}, err
	}
	query.IncludeItemTypes = types
	query.MediaTypes, err = normalizeQueryValues(query.MediaTypes, map[string]string{
		"audio": "Audio", "video": "Video",
	})
	if err != nil {
		return Query{}, err
	}
	for _, id := range query.Ids {
		if strings.TrimSpace(id) == "" || strings.ContainsRune(id, '\x00') {
			return Query{}, ErrInvalidInput
		}
	}
	query, err = normalizeEntityFilters(query)
	if err != nil {
		return Query{}, err
	}
	query, err = normalizeMusicFilters(query)
	if err != nil {
		return Query{}, err
	}
	return normalizeNavigationFilters(query)
}

func normalizeEntityFilters(query Query) (Query, error) {
	for _, values := range [][]int64{query.GenreIds, query.TagIds, query.StudioIds} {
		if len(values) > 1024 {
			return Query{}, ErrInvalidInput
		}
		for _, id := range values {
			if id <= 0 {
				return Query{}, ErrInvalidInput
			}
		}
	}
	for _, values := range [][]string{query.Genres, query.Tags, query.Studios, query.PersonTypes} {
		if len(values) > 1024 {
			return Query{}, ErrInvalidInput
		}
		for _, name := range values {
			if !validEntityFilterName(name) {
				return Query{}, ErrInvalidInput
			}
		}
	}
	if query.Person != "" && !validEntityFilterName(query.Person) {
		return Query{}, ErrInvalidInput
	}
	if len(query.PersonIds) > 1024 {
		return Query{}, ErrInvalidInput
	}
	for _, value := range query.PersonIds {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
			return Query{}, ErrInvalidInput
		}
	}
	// Keep names intact so filtering uses the same PostgreSQL normalization as
	// the entity registry, including its treatment of non-ASCII whitespace.
	return query, nil
}

func validEntityFilterName(name string) bool {
	return len(name) <= 65536 && utf8.ValidString(name) && strings.TrimSpace(name) != "" && !strings.ContainsRune(name, '\x00')
}

func normalizeQueryValues(values []string, allowed map[string]string) ([]string, error) {
	normalized := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		canonical, ok := allowed[strings.ToLower(strings.TrimSpace(value))]
		if !ok {
			return nil, ErrInvalidInput
		}
		if !seen[canonical] {
			normalized = append(normalized, canonical)
			seen[canonical] = true
		}
	}
	return normalized, nil
}

func itemQuerySQL(query Query, access libraryAccess, parentLibraryID string) (string, string, []any) {
	return itemQuerySQLWithExtraIDs(query, access, parentLibraryID, false)
}

func itemQuerySQLWithExtraIDs(query Query, access libraryAccess, parentLibraryID string, explicitExtras bool) (string, string, []any) {
	explicitExtras = explicitExtras && len(query.Ids) != 0
	var args []any
	var conditions []string
	var policyParams *policySQLParameters
	if access.all {
		args = []any{}
		if !access.administrator && !access.noCollections && access.hasUnrestrictedContentPolicy() {
			policyParams = &policySQLParameters{}
		}
	} else {
		args = []any{access.all, access.folders}
	}
	visibility := access.ordinarySQLWithParameters("i", policyParams)
	if explicitExtras {
		visibility = "(" + visibility + " OR (" + database.ExtraResourceItemSQL("i", true) + " AND " + access.directSQLWithParameters("i", policyParams) + ")" + ")"
	}
	if policyParams != nil {
		args = append(args, policyParams.arguments...)
	}
	if access.all {
		conditions = []string{visibility}
	} else {
		conditions = []string{"($1::boolean OR i.library_id = ANY($2::text[]) OR i.library_id = " + policySQLString(collectionLibraryID) + ")", visibility}
	}
	prefix := ""
	if query.ParentID != "" {
		args = append(args, query.ParentID, parentLibraryID)
		pParent := fmt.Sprintf("$%d", len(args)-1)
		pLib := fmt.Sprintf("$%d", len(args))
		childOrdinary := access.ordinaryItemVisibilitySQL("child")
		if query.Recursive {
			if query.ParentID == parentLibraryID && parentLibraryID != collectionLibraryID &&
				access.noThemes && access.noExtras && !explicitExtras && !query.expectedEpisodePopulation {
				// Top-level library roots with no active theme/extra subtrees
				// contain every visible non-CollectionFolder item belonging to
				// that library. Skipping the recursive CTE lets PostgreSQL use
				// items_library_sort_idx and items_library_type_created_idx directly.
				conditions = append(conditions, "i.library_id = "+pLib, "i.id <> "+pParent, "i.type <> 'CollectionFolder'")
			} else {
				// UNION bounds traversal even if corrupt rows contain a parent cycle.
				// Carry is_folder so leaf rows never probe items_library_parent_idx.
				prefix = `WITH RECURSIVE descendants AS (
				SELECT child.id, child.library_id, child.is_folder FROM items child
				WHERE child.parent_id = ` + pParent + ` AND child.library_id = ` + pLib + ` AND ` + childOrdinary + `
				UNION
				SELECT child.id, child.library_id, child.is_folder FROM items child
				JOIN descendants parent ON child.parent_id = parent.id
					AND child.library_id = parent.library_id
				WHERE parent.is_folder AND ` + childOrdinary + `
			) `
				membership := "i.id IN (SELECT id FROM descendants)"
				if query.expectedEpisodePopulation {
					// Expected rows are leaves of an authorized physical parent;
					// they are deliberately absent from the physical traversal.
					membership = "(" + membership + " OR (i.expected_episode IS NOT NULL AND (i.parent_id=" + pParent + " OR i.parent_id IN (SELECT id FROM descendants))))"
				}
				if explicitExtras {
					// Only ordinary ancestors are traversable. An explicitly selected
					// extra may be a leaf owned by the parent or an ordinary descendant;
					// it cannot expand the traversal into another auxiliary subtree.
					membership = "(" + membership + " OR (" + database.ExtraResourceItemSQL("i", true) +
						" AND (i.parent_id = " + pParent + " OR i.parent_id IN (SELECT id FROM descendants))))"
				}
				conditions = append(conditions, membership, "i.id <> "+pParent, "i.library_id = "+pLib)
			}
		} else {
			conditions = append(conditions, "i.parent_id = "+pParent, "i.library_id = "+pLib)
		}
	} else if len(query.Ids) == 0 {
		if query.Recursive {
			conditions = append(conditions, "i.type <> 'CollectionFolder'")
		} else if !hasEntityFilters(query) {
			conditions = append(conditions, "i.parent_id IS NULL", "i.type = 'CollectionFolder'", "i.id = i.library_id")
		}
	}
	if len(query.IncludeItemTypes) != 0 {
		if len(query.IncludeItemTypes) == 1 && !explicitExtras {
			args = append(args, query.IncludeItemTypes[0])
			conditions = append(conditions, fmt.Sprintf("i.type = $%d::text", len(args)))
		} else {
			args = append(args, query.IncludeItemTypes)
			itemType := "i.type"
			if explicitExtras {
				// A trailer is internally playable Video, but its public item type
				// must match its DTO when a caller selects known attachment IDs.
				itemType = `(CASE WHEN EXISTS (SELECT 1 FROM item_extra_resources type_extra
					WHERE type_extra.resource_item_id=i.id AND type_extra.active AND type_extra.kind='trailer')
					THEN 'Trailer' ELSE i.type END)`
			}
			conditions = append(conditions, fmt.Sprintf("%s = ANY($%d::text[])", itemType, len(args)))
		}
		if isCollectionOnlyItemTypes(query.IncludeItemTypes) && !access.administrator && !access.noCollections &&
			query.ParentID == "" && len(query.Ids) == 0 && !explicitExtras && !query.expectedEpisodePopulation {
			// Drive Playlist/BoxSet listing from the caller's owned, shared, and
			// public collections via indexed UNION instead of scanning every user's
			// collections in items.
			var userRef string
			if policyParams != nil && policyParams.positions["user"] != "" {
				userRef = policyParams.positions["user"]
			} else {
				args = append(args, access.userID)
				userRef = fmt.Sprintf("$%d::text", len(args))
			}
			var kindPred, shareKindPred string
			if len(query.IncludeItemTypes) == 1 {
				args = append(args, query.IncludeItemTypes[0])
				pKind := fmt.Sprintf("$%d::text", len(args))
				kindPred = "kind = " + pKind
				shareKindPred = "c.kind = " + pKind
			} else {
				args = append(args, query.IncludeItemTypes)
				pKinds := fmt.Sprintf("$%d::text[]", len(args))
				kindPred = "kind = ANY(" + pKinds + ")"
				shareKindPred = "c.kind = ANY(" + pKinds + ")"
			}
			visibleCollectionsCTE := `visible_collections AS MATERIALIZED (
				SELECT item_id FROM media_collections WHERE owner_id = ` + userRef + ` AND ` + kindPred + `
				UNION
				SELECT s.collection_id AS item_id FROM media_collection_shares s
				JOIN media_collections c ON c.item_id = s.collection_id
				WHERE s.user_id = ` + userRef + ` AND ` + shareKindPred + `
				UNION
				SELECT item_id FROM media_collections WHERE is_public AND ` + kindPred + `
			)`
			prefix = appendItemQueryCTE(prefix, visibleCollectionsCTE)
			conditions = append(conditions, "i.id IN (SELECT item_id FROM visible_collections)")
		}
	}
	// Classify numbered seasons and episodes, not every item with a default
	// zero index. Comparing the entire predicate preserves other item types
	// when a caller explicitly excludes specials from a mixed item query.
	for _, flag := range []struct {
		value     *bool
		predicate string
	}{
		{query.IsFolder, "i.is_folder"},
		{query.IsSpecialSeason, "(i.type = 'Season' AND i.index_number = 0)"},
		{query.IsSpecialEpisode, "(i.type = 'Episode' AND i.parent_index_number = 0)"},
		{query.IsStandaloneSpecial, standaloneSpecialSQL()},
	} {
		if flag.value != nil {
			args = append(args, *flag.value)
			conditions = append(conditions, fmt.Sprintf("%s = $%d::boolean", flag.predicate, len(args)))
		}
	}
	if query.ParentIndexNumber != nil {
		args = append(args, *query.ParentIndexNumber)
		conditions = append(conditions, fmt.Sprintf("i.parent_index_number = $%d::integer", len(args)))
	}
	if len(query.Ids) != 0 {
		args = append(args, query.Ids)
		conditions = append(conditions, fmt.Sprintf("i.id = ANY($%d::text[])", len(args)))
	}
	if len(query.MediaTypes) != 0 {
		args = append(args, query.MediaTypes)
		conditions = append(conditions, fmt.Sprintf(`(CASE WHEN i.type = 'Audio' THEN 'Audio'
			WHEN i.type IN ('Movie', 'Episode', 'Video', 'MusicVideo') THEN 'Video' ELSE '' END) = ANY($%d::text[])`, len(args)))
	}
	if query.SearchTerm != "" {
		if grams := searchHintNGrams(query.SearchTerm); len(grams) != 0 {
			args = append(args, grams)
			conditions = append(conditions, fmt.Sprintf("goby_search_grams(i.name) @> $%d::text[]", len(args)))
		}
		args = append(args, "%"+escapeLikeLiteral(query.SearchTerm)+"%")
		conditions = append(conditions, fmt.Sprintf("i.name ILIKE $%d ESCAPE E'\\\\'", len(args)))
	}
	conditions, args = addEntityConditions(query, conditions, args)
	conditions, args = addMusicConditions(query, conditions, args)
	conditions, args = addNavigationConditions(query, conditions, args)
	conditions, args = addUserDataConditions(query, conditions, args, access)
	if len(query.ListItemIds) != 0 {
		var membershipCondition string
		prefix, membershipCondition, args = collectionMembershipCTE(prefix, "i", query.ListItemIds, access, args, policyParams)
		conditions = append(conditions, membershipCondition)
	}
	return access.scopeSQLWithParameters(prefix, policyParams), access.scopeSQLWithParameters(strings.Join(conditions, " AND "), policyParams), args
}

func hasEntityFilters(query Query) bool {
	return len(query.GenreIds)+len(query.TagIds)+len(query.StudioIds)+len(query.PersonIds)+
		len(query.Genres)+len(query.Tags)+len(query.Studios)+len(query.PersonTypes)+
		len(query.ArtistIds)+len(query.AlbumArtistIds)+len(query.AlbumIds) != 0 || query.Person != ""
}

func addEntityConditions(query Query, conditions []string, args []any) ([]string, []any) {
	for _, facet := range []struct {
		kind  string
		ids   []int64
		names []string
	}{
		{kind: "Genre", ids: query.GenreIds, names: query.Genres},
		{kind: "Tag", ids: query.TagIds, names: query.Tags},
		{kind: "Studio", ids: query.StudioIds, names: query.Studios},
	} {
		matches := make([]string, 0, 2)
		if len(facet.ids) != 0 {
			args = append(args, facet.ids)
			matches = append(matches, fmt.Sprintf("entity.id = ANY($%d::bigint[])", len(args)))
		}
		if len(facet.names) != 0 {
			args = append(args, facet.names)
			param := len(args)
			matches = append(matches, entityNormalizedHashMatch(param)+" AND "+entityNameMatch("entity.normalized_name", param))
		}
		for _, match := range matches {
			conditions = append(conditions, `EXISTS (SELECT 1 FROM item_entities association
				JOIN catalog_entities entity ON entity.id = association.entity_id
				WHERE association.item_id = i.id AND entity.kind = '`+facet.kind+`'
				AND (`+match+"))")
		}
	}
	if query.Person == "" && len(query.PersonIds) == 0 && len(query.PersonTypes) == 0 {
		return conditions, args
	}
	personConditions := []string{"association.item_id = i.id", "entity.kind = 'Person'"}
	if query.Person != "" {
		args = append(args, query.Person)
		param := len(args)
		personConditions = append(personConditions,
			fmt.Sprintf("entity.normalized_hash = sha256(convert_to(lower(btrim($%d::text)), 'UTF8'))", param),
			fmt.Sprintf("entity.normalized_name = lower(btrim($%d::text))", param))
	}
	if len(query.PersonIds) != 0 {
		args = append(args, query.PersonIds)
		personConditions = append(personConditions, fmt.Sprintf("entity.id = ANY($%d::bigint[])", len(args)))
	}
	if len(query.PersonTypes) != 0 {
		args = append(args, query.PersonTypes)
		personConditions = append(personConditions, entityNameMatch("lower(btrim(association.credit_type))", len(args)))
	}
	conditions = append(conditions, `EXISTS (SELECT 1 FROM item_entities association
		JOIN catalog_entities entity ON entity.id = association.entity_id
		WHERE `+strings.Join(personConditions, " AND ")+")")
	return conditions, args
}

func entityNameMatch(column string, parameter int) string {
	return fmt.Sprintf("%s IN (SELECT lower(btrim(value)) FROM unnest($%d::text[]) AS names(value))", column, parameter)
}

func entityNormalizedHashMatch(parameter int) string {
	return fmt.Sprintf("entity.normalized_hash IN (SELECT sha256(convert_to(lower(btrim(value)), 'UTF8')) FROM unnest($%d::text[]) AS names(value))", parameter)
}

func escapeLikeLiteral(value string) string {
	return catalogmodel.EscapeLikeLiteral(value)
}

func (s *Store) scanItem(row rowScanner, additional ...any) (Item, error) {
	return scanItemWithCache(s.mediaInfoCachePtr(), row, additional...)
}

func scanItem(row rowScanner, additional ...any) (Item, error) {
	return scanItemWithCache(nil, row, additional...)
}

func scanItemWithCache(cache *mediaInfoDecodeCache, row rowScanner, additional ...any) (Item, error) {
	var item Item
	var encoded, encodedMetadata, encodedEntities, encodedAlbum, encodedTVParents, encodedIntro, encodedCredits []byte
	destinations := []any{&item.ID, &item.LibraryID, &item.ParentID, &item.Name, &item.SortName,
		&item.Type, &item.Path, &item.Overview, &item.IsFolder, &item.IndexNumber,
		&item.ParentIndexNumber, &item.CreatedAt, &encoded, &encodedMetadata, &encodedEntities, &item.ChildCount, &encodedAlbum, &encodedTVParents, &encodedIntro, &encodedCredits}
	err := row.Scan(append(destinations, additional...)...)
	if err != nil {
		return Item{}, err
	}
	if len(encoded) != 0 && string(encoded) != "null" {
		decoded, err := cache.decode(encoded)
		if err != nil {
			return Item{}, fmt.Errorf("decode item media: %w", err)
		}
		item.Media = decoded
	}
	if len(encodedMetadata) != 0 {
		if err := json.Unmarshal(encodedMetadata, &item.Metadata); err != nil {
			return Item{}, fmt.Errorf("decode item local metadata: %w", err)
		}
	}
	if err := json.Unmarshal(encodedEntities, &item.Entities); err != nil {
		return Item{}, fmt.Errorf("decode item entities: %w", err)
	}
	if len(encodedAlbum) != 0 {
		if err := json.Unmarshal(encodedAlbum, &item.Album); err != nil {
			return Item{}, fmt.Errorf("decode item album: %w", err)
		}
	}
	if len(encodedTVParents) != 0 {
		var parents struct {
			Series, Season *TVParentRef
		}
		if err := json.Unmarshal(encodedTVParents, &parents); err != nil {
			return Item{}, fmt.Errorf("decode item television parents: %w", err)
		}
		item.Series, item.Season = parents.Series, parents.Season
	}
	if err := projectItemIntro(&item, encodedIntro); err != nil {
		return Item{}, err
	}
	if err := projectItemCredits(&item, encodedCredits); err != nil {
		return Item{}, err
	}
	return item, nil
}

func scanLibrary(row rowScanner) (Library, error) {
	var library Library
	var options []byte
	err := row.Scan(&library.ID, &library.Name, &library.CollectionType, &library.Paths,
		&library.CreatedAt, &library.LastScanAt, &library.Revision, &options)
	if err == nil {
		library.Options = &LibraryOptions{}
		err = json.Unmarshal(options, library.Options)
	}
	return library, err
}
