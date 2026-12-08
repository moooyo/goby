package library

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
)

const browseCountCacheLimit = 2048

type browseCountKey struct {
	parentID  string
	recursive bool
	itemType  string
}

type browseCountEntry struct {
	catalogEpoch int64
	totalCount   int
}

type browseCatalogCache struct {
	observedCat   atomic.Int64
	cleanFlagsCat atomic.Int64
	counts        boundedCache[browseCountKey, *browseCountEntry]
}

func (c *browseCatalogCache) clear() {
	c.observedCat.Store(0)
	c.cleanFlagsCat.Store(0)
	c.counts.clear()
}

func (c *browseCatalogCache) observeAndPromoteFlags(beforeObserved, catEpoch int64, cleanSnap bool) {
	if catEpoch <= 0 {
		return
	}
	advanceAtomicMax(&c.observedCat, catEpoch)
	if cleanSnap && beforeObserved == catEpoch {
		advanceAtomicMax(&c.cleanFlagsCat, catEpoch)
	}
}

func (c *browseCatalogCache) promoteCount(beforeObserved, catEpoch int64, cleanSnap bool, key browseCountKey, totalCount int) {
	if catEpoch <= 0 || !cleanSnap || beforeObserved != catEpoch {
		return
	}
	c.counts.put(browseCountCacheLimit, key, &browseCountEntry{
		catalogEpoch: catEpoch,
		totalCount:   totalCount,
	})
}

func itemsSingleQueryEligible(ctx context.Context, query Query, resumeOrder, explicitExtras, countOnly bool) bool {
	if query.UserID == "" || query.ApplicationCredentialID != "" || collectionAdministrator(ctx) != nil {
		return false
	}
	if resumeOrder || explicitExtras || countOnly || query.expectedEpisodePopulation {
		return false
	}
	if !query.Projection.Browse || !query.Projection.EntitiesDisabled || !query.Projection.MarkersDisabled ||
		!query.Projection.SubtitlesDisabled || !query.Projection.CollectionSharesDisabled {
		return false
	}
	if !queryHasCacheableShape(query) {
		return false
	}
	if query.Resumable || query.IsPlayed != nil || query.IsFavorite != nil || query.IsFavoriteOrLikes != nil || query.Likes != nil {
		return false
	}
	if len(query.ListItemIds) != 0 || len(query.MediaTypes) != 0 || query.IsFolder != nil ||
		query.ParentIndexNumber != nil || query.IsSpecialSeason != nil || query.IsSpecialEpisode != nil ||
		query.IsMissing != nil || query.IsPlaceHolder != nil || query.IsVirtualUnaired != nil || query.IsUnaired != nil {
		return false
	}
	if itemSortUsesUserData(query.SortBy) || seriesDisplayOrderBrowseQuery(query) {
		return false
	}
	if query.ParentID == collectionLibraryID {
		return false
	}
	if itemTypesExcludeCollections(query.IncludeItemTypes) {
		return true
	}
	// Allow global SearchTerm browse (which excludes CollectionFolder and enforces collection ACL inline).
	return query.ParentID == "" && query.Recursive && query.SearchTerm != ""
}

func itemsQueryCountCacheKey(query Query) (browseCountKey, bool) {
	if query.ParentID == "" || query.SearchTerm != "" || hasEntityFilters(query) ||
		len(query.IncludeItemTypes) != 1 || !itemTypesExcludeCollections(query.IncludeItemTypes) {
		return browseCountKey{}, false
	}
	return browseCountKey{
		parentID:  query.ParentID,
		recursive: query.Recursive,
		itemType:  query.IncludeItemTypes[0],
	}, true
}

func itemsQueryMayReturnFolders(query Query) bool {
	if len(query.IncludeItemTypes) == 0 {
		return true
	}
	for _, kind := range query.IncludeItemTypes {
		switch kind {
		case "Series", "Season", "Folder", "MusicAlbum", "MusicArtist", "CollectionFolder", PlaylistKind, BoxSetKind:
			return true
		}
	}
	return false
}

func xid8GreaterOrEqual(a, b string) bool {
	av, errA := strconv.ParseUint(a, 10, 64)
	bv, errB := strconv.ParseUint(b, 10, 64)
	if errA != nil || errB != nil {
		return false
	}
	return av >= bv
}

func (s *Store) tryQueryItemsSingleQuery(ctx context.Context, query Query, resumeOrder, explicitExtras, countOnly bool) (ItemResult, bool, error) {
	if s == nil || s.pool == nil || !itemsSingleQueryEligible(ctx, query, resumeOrder, explicitExtras, countOnly) {
		return ItemResult{}, false, nil
	}

	beforeObserved := s.browseCache.observedCat.Load()
	cleanFlagsCat := s.browseCache.cleanFlagsCat.Load()

	countKey, isCountCacheable := itemsQueryCountCacheKey(query)
	var (
		useCachedCount bool
		cachedCountCat int64
		cachedCount    int
	)
	if isCountCacheable && cleanFlagsCat > 0 {
		if entry, ok := s.browseCache.counts.get(countKey); ok && entry != nil && entry.catalogEpoch == cleanFlagsCat {
			useCachedCount = true
			cachedCountCat = entry.catalogEpoch
			cachedCount = entry.totalCount
		}
	}

	mayReturnFolders := itemsQueryMayReturnFolders(query)
	includePlayedIDs := mayReturnFolders && !query.Projection.UserDataDisabled
	excludeCollections := itemTypesExcludeCollections(query.IncludeItemTypes)

	args := []any{query.UserID}
	var flagChecks []string
	if useCachedCount {
		args = append(args, cachedCountCat)
		flagChecks = append(flagChecks, fmt.Sprintf(`(`+runtimeCatalogEpochExprSQL+` = $%d::bigint) AS no_themes_extras`, len(args)))
	} else if cleanFlagsCat > 0 {
		args = append(args, cleanFlagsCat)
		flagChecks = append(flagChecks, fmt.Sprintf(`((`+runtimeCatalogEpochExprSQL+` = $%d::bigint) OR NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1) OR EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1))) AS no_themes_extras`, len(args)))
	} else {
		flagChecks = append(flagChecks, `NOT (EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1) OR EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS no_themes_extras`)
	}

	parentParam := ""
	if query.ParentID != "" {
		args = append(args, query.ParentID)
		parentParam = fmt.Sprintf("$%d", len(args))
		flagChecks = append(flagChecks,
			`COALESCE((SELECT p.library_id FROM items p WHERE p.id = `+parentParam+` AND p.library_id <> `+policySQLString(collectionLibraryID)+` AND `+database.CatalogPathVisibleSQL("p")+`), '') AS parent_lib_id`,
		)
	} else {
		flagChecks = append(flagChecks, `''::text AS parent_lib_id`)
	}

	var parentOKExpr string
	if query.ParentID == "" {
		parentOKExpr = "true"
	} else if query.Recursive {
		// Require top-level library root so we never need WITH RECURSIVE descendants.
		parentOKExpr = `(parent_lib_id <> '' AND parent_lib_id = ` + parentParam + `)`
	} else {
		parentOKExpr = `(parent_lib_id <> '')`
	}

	conditions := []string{
		"(SELECT can_fast FROM flags)",
		database.CatalogPathVisibleSQL("i"),
	}
	if query.ParentID != "" {
		if query.Recursive {
			conditions = append(conditions, "i.library_id = "+parentParam, "i.id <> "+parentParam, "i.type <> 'CollectionFolder'")
		} else {
			conditions = append(conditions, "i.parent_id = "+parentParam, "i.library_id = (SELECT parent_lib_id FROM flags)")
		}
	} else if query.Recursive {
		conditions = append(conditions, "i.type <> 'CollectionFolder'")
	}

	if len(query.IncludeItemTypes) == 1 {
		args = append(args, query.IncludeItemTypes[0])
		conditions = append(conditions, fmt.Sprintf("i.type = $%d::text", len(args)))
	} else if len(query.IncludeItemTypes) > 1 {
		args = append(args, query.IncludeItemTypes)
		conditions = append(conditions, fmt.Sprintf("i.type = ANY($%d::text[])", len(args)))
	}
	if !excludeCollections {
		conditions = append(conditions, `((SELECT is_administrator FROM actor) OR i.type NOT IN ('Playlist','BoxSet') OR EXISTS (SELECT 1 FROM media_collections collection_acl WHERE collection_acl.item_id=i.id AND collection_acl.kind=i.type AND (collection_acl.is_public OR collection_acl.owner_id=$1::text OR EXISTS (SELECT 1 FROM media_collection_shares collection_share WHERE collection_share.collection_id=collection_acl.item_id AND collection_share.user_id=$1::text))))`)
	}
	if query.SearchTerm != "" {
		if grams := searchHintNGrams(query.SearchTerm); len(grams) > 0 {
			args = append(args, grams)
			conditions = append(conditions, fmt.Sprintf("goby_search_grams(i.name) @> $%d::text[]", len(args)))
		}
		args = append(args, "%"+escapeLikePattern(query.SearchTerm)+"%")
		conditions = append(conditions, fmt.Sprintf(`i.name ILIKE $%d ESCAPE '\'`, len(args)))
	}
	if hasEntityFilters(query) {
		conditions, args = addEntityConditions(query, conditions, args)
	}

	filter := strings.Join(conditions, " AND ")
	order := itemOrderSQLWithDisplayOrder(query, 0, false)

	var totalExpr string
	if useCachedCount {
		args = append(args, cachedCount)
		totalExpr = fmt.Sprintf("$%d::integer AS total_count", len(args))
	} else {
		totalExpr = "count(*) OVER () AS total_count"
	}

	args = append(args, query.Limit, query.StartIndex)
	pagination := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))

	var sb strings.Builder
	cols := itemQueryColumns(query)
	unrestrictedNoAux := unrestrictedLibraryAccess()
	unrestrictedNoAux.noThemes, unrestrictedNoAux.noExtras, unrestrictedNoAux.noCollections = true, true, true
	cols = unrestrictedNoAux.scopeSQL(cols)
	itemCols := singleQueryItemColumns(query, cols, unrestrictedNoAux)

	sb.WriteString(`WITH actor AS MATERIALIZED (
		SELECT is_administrator, is_disabled, policy FROM users WHERE id = $1
	), raw_flags AS MATERIALIZED (
		SELECT `)
	sb.WriteString(strings.Join(flagChecks, ", "))
	sb.WriteString(`, ` + runtimeCatalogEpochExprSQL + ` AS cat_epoch,
			(pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())) AS clean_snap,
			pg_snapshot_xmin(pg_current_snapshot())::text AS snap_xmin
	), flags AS MATERIALIZED (
		SELECT no_themes_extras, parent_lib_id, cat_epoch, clean_snap, snap_xmin,
			(no_themes_extras AND ` + parentOKExpr + ` AND NOT (SELECT is_disabled FROM actor)) AS can_fast
		FROM raw_flags
	), `)
	if useCachedCount {
		// Cached count path: LIMIT/OFFSET touches only the returned page rows, so
		// project item columns directly inside selected_page and avoid a second
		// items_pkey lookup (and avoid generic-plan Hash Right Join / Seq Scan).
		sb.WriteString(`selected_page AS MATERIALIZED (
		SELECT ordered_page.*, ` + totalExpr + `, row_number() OVER () AS page_ord FROM (
			SELECT ` + itemCols + `
			FROM items i
			WHERE ` + filter + `
			ORDER BY ` + order + pagination + `
		) ordered_page
	)`)
	} else {
		// Live count(*) OVER () path: keep selected_page as an Index Only Scan on i.id,
		// then fetch the returned page rows via LATERAL (... LIMIT 1) so PostgreSQL
		// always uses items_pkey even in generic prepared plans.
		sb.WriteString(`selected_page AS MATERIALIZED (
		SELECT id, total_count, row_number() OVER () AS page_ord FROM (
			SELECT i.id, ` + totalExpr + `
			FROM items i
			WHERE ` + filter + `
			ORDER BY ` + order + pagination + `
		) ordered_page
	)`)
	}
	if includePlayedIDs {
		sb.WriteString(`, caller_played AS MATERIALIZED (
			SELECT COALESCE((
				SELECT array_agg(item_id) FROM user_item_data WHERE user_id = $1 AND played
			), '{}'::text[]) AS played_ids
		)`)
	}

	sb.WriteString(` SELECT
		a.is_administrator, a.is_disabled,
		CASE WHEN page.page_ord = 1 OR page.id IS NULL THEN a.policy ELSE NULL END,
		f.can_fast, f.no_themes_extras, f.parent_lib_id, f.cat_epoch, f.clean_snap, f.snap_xmin, `)
	if includePlayedIDs {
		sb.WriteString(`CASE WHEN page.page_ord = 1 OR page.id IS NULL THEN cp.played_ids ELSE NULL END, `)
	}
	sb.WriteString(`page.id IS NOT NULL AS has_item, COALESCE(page.total_count, 0), `)
	if useCachedCount {
		sb.WriteString(singleQueryCoalescedRowAliasColumns("page"))
		sb.WriteString(`,
		COALESCE(d.playback_position_ticks, 0), COALESCE(d.play_count, 0),
		COALESCE(d.is_favorite, false), COALESCE(d.played, false),
		d.last_played_at, d.rating, d.likes, COALESCE(d.hide_from_resume, false)
	FROM actor a
	CROSS JOIN flags f `)
		if includePlayedIDs {
			sb.WriteString(`CROSS JOIN caller_played cp `)
		}
		sb.WriteString(`LEFT JOIN selected_page page ON true
	LEFT JOIN LATERAL (
		SELECT ud.playback_position_ticks, ud.play_count, ud.is_favorite, ud.played,
			ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
		FROM user_item_data ud
		WHERE ud.user_id = $1 AND ud.item_id = page.id
		LIMIT 1
	) d ON true
	ORDER BY page.page_ord NULLS LAST`)
	} else {
		sb.WriteString(singleQueryCoalescedRowAliasColumns("row_item"))
		sb.WriteString(`,
		COALESCE(row_item.playback_position_ticks, 0), COALESCE(row_item.play_count, 0),
		COALESCE(row_item.is_favorite, false), COALESCE(row_item.played, false),
		row_item.last_played_at, row_item.rating, row_item.likes, COALESCE(row_item.hide_from_resume, false)
	FROM actor a
	CROSS JOIN flags f `)
		if includePlayedIDs {
			sb.WriteString(`CROSS JOIN caller_played cp `)
		}
		sb.WriteString(`LEFT JOIN selected_page page ON true
	LEFT JOIN LATERAL (
		SELECT ` + itemCols + `,
			ud.playback_position_ticks, ud.play_count, ud.is_favorite, ud.played,
			ud.last_played_at, ud.rating, ud.likes, ud.hide_from_resume
		FROM items i
		LEFT JOIN user_item_data ud ON ud.user_id = $1 AND ud.item_id = i.id
		WHERE i.id = page.id
		LIMIT 1
	) row_item ON true
	ORDER BY page.page_ord NULLS LAST`)
	}

	var rows pgx.Rows
	var err error
	if usePoolCachedStatement(s.pool) {
		queryArgs := make([]any, 0, len(args)+1)
		queryArgs = append(queryArgs, pgx.QueryExecModeCacheStatement)
		queryArgs = append(queryArgs, args...)
		rows, err = s.pool.Query(ctx, sb.String(), queryArgs...)
	} else {
		rows, err = s.pool.Query(ctx, sb.String(), args...)
	}
	if err != nil {
		return ItemResult{}, true, fmt.Errorf("query items fast path: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return ItemResult{}, true, fmt.Errorf("read items fast path: %w", err)
		}
		return ItemResult{}, true, ErrForbidden
	}

	var (
		administrator, disabled, canFast, noThemesExtras, cleanSnap, hasItem bool
		policyRaw                                                            []byte
		parentLibID, snapXmin                                                string
		catEpoch                                                             int64
		playedIDs                                                            []string
		totalCount                                                           int
		access                                                               libraryAccess
		items                                                                = make([]Item, 0, min(query.Limit, 64))
		hasFolderItems                                                       bool
	)
	first := true
	for {
		var (
			rowPolicyRaw      []byte
			rowPlayedIDs      []string
			item              Item
			mediaRaw, metaRaw []byte
			entitiesRaw       []byte
			albumChildCount   *int64
			albumRaw          []byte
			tvParentsRaw      []byte
			ud                UserData
		)
		scanArgs := []any{
			&administrator, &disabled, &rowPolicyRaw,
			&canFast, &noThemesExtras, &parentLibID, &catEpoch, &cleanSnap, &snapXmin,
		}
		if includePlayedIDs {
			scanArgs = append(scanArgs, &rowPlayedIDs)
		}
		scanArgs = append(scanArgs,
			&hasItem, &totalCount,
			&item.ID, &item.LibraryID, &item.ParentID, &item.Name,
			&item.SortName, &item.Type, &item.Path, &item.Overview,
			&item.IsFolder, &item.IndexNumber, &item.ParentIndexNumber, &item.CreatedAt,
			&mediaRaw, &metaRaw, &entitiesRaw, &albumChildCount, &albumRaw, &tvParentsRaw,
			&ud.PlaybackPositionTicks, &ud.PlayCount, &ud.IsFavorite, &ud.Played,
			&ud.LastPlayedDate, &ud.Rating, &ud.Likes, &ud.HideFromResume,
		)
		if err := rows.Scan(scanArgs...); err != nil {
			return ItemResult{}, true, fmt.Errorf("scan items fast path: %w", err)
		}
		if first {
			first = false
			policyRaw = rowPolicyRaw
			playedIDs = rowPlayedIDs
			if disabled {
				return ItemResult{}, true, ErrForbidden
			}
			access, err = parseLibraryPolicy(policyRaw)
			if err != nil {
				return ItemResult{}, true, err
			}
			access.userID, access.administrator = query.UserID, administrator
			if administrator {
				access.all = true
			}
			if !canFast || !access.hasUnrestrictedContentPolicy() {
				if useCachedCount && catEpoch != cachedCountCat {
					s.browseCache.counts.delete(countKey)
				}
				return ItemResult{}, false, nil
			}
			if query.ParentID == "" {
				if !access.all {
					return ItemResult{}, false, nil
				}
			} else if !access.all && !slices.Contains(access.folders, parentLibID) {
				return ItemResult{}, true, ErrNotFound
			}
			if !excludeCollections && (!access.policy.AllowsFeature(identity.FeaturePlaylists) || !access.policy.AllowsFeature(identity.FeatureCollections)) {
				return ItemResult{}, false, nil
			}
		}
		if hasItem {
			if validCollectionKind(item.Type) || item.Type == "CollectionFolder" {
				return ItemResult{}, false, nil
			}
			if len(mediaRaw) != 0 && string(mediaRaw) != "null" {
				decoded, err := s.decodeMediaInfo(mediaRaw)
				if err != nil {
					return ItemResult{}, true, fmt.Errorf("decode fast item media: %w", err)
				}
				item.Media = decoded
			}
			if len(metaRaw) != 0 && string(metaRaw) != "null" {
				if err := json.Unmarshal(metaRaw, &item.Metadata); err != nil {
					return ItemResult{}, true, fmt.Errorf("decode fast item metadata: %w", err)
				}
			}
			if len(entitiesRaw) != 0 && string(entitiesRaw) != "null" && string(entitiesRaw) != "{}" {
				if err := json.Unmarshal(entitiesRaw, &item.Entities); err != nil {
					return ItemResult{}, true, fmt.Errorf("decode fast item entities: %w", err)
				}
			}
			if albumChildCount != nil {
				c := int(*albumChildCount)
				item.ChildCount = &c
			}
			if len(albumRaw) != 0 && string(albumRaw) != "null" {
				if err := json.Unmarshal(albumRaw, &item.Album); err != nil {
					return ItemResult{}, true, fmt.Errorf("decode fast item album: %w", err)
				}
			}
			if len(tvParentsRaw) != 0 && string(tvParentsRaw) != "null" {
				var parents struct {
					Series *TVParentRef
					Season *TVParentRef
				}
				if err := json.Unmarshal(tvParentsRaw, &parents); err != nil {
					return ItemResult{}, true, fmt.Errorf("decode fast item tv parents: %w", err)
				}
				item.Series, item.Season = parents.Series, parents.Season
			}
			item.CanPlay = access.canPlay
			item.Subtitles = []Subtitle{}
			item.BitmapSubtitles = []BitmapSubtitle{}
			item.bitmapSubtitleFacts = []storedBitmapSubtitle{}
			if !query.Projection.UserDataDisabled && supportsUserData(item.Type) {
				ud.ItemID = item.ID
				if ud.LastPlayedDate != nil {
					utc := ud.LastPlayedDate.UTC()
					ud.LastPlayedDate = &utc
				}
				udCopy := ud
				item.UserData = &udCopy
				if item.IsFolder {
					hasFolderItems = true
				}
			}
			items = append(items, item)
		}
		if !rows.Next() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return ItemResult{}, true, fmt.Errorf("read items fast path: %w", err)
	}

	if !useCachedCount && len(items) == 0 && query.StartIndex > 0 {
		// Fall back so exact TotalRecordCount is computed when StartIndex >= TotalRecordCount.
		return ItemResult{}, false, nil
	}
	if useCachedCount && len(items) == 0 {
		totalCount = cachedCount
	}

	// Derive folder UserData (Series/Season UnplayedItemCount + Played) from folderLeafCache
	// with zero additional SQL round-trips when every returned folder is cached at catEpoch.
	if hasFolderItems {
		if !includePlayedIDs {
			return ItemResult{}, false, nil
		}
		playedSet := make(map[string]struct{}, len(playedIDs))
		for _, pid := range playedIDs {
			playedSet[pid] = struct{}{}
		}
		for i := range items {
			item := &items[i]
			if !item.IsFolder || !supportsUserData(item.Type) || item.UserData == nil {
				continue
			}
			entry, ok := s.folderLeafCache.entries.get(item.ID)
			if !ok || entry == nil || entry.catalogEpoch != catEpoch || !xid8GreaterOrEqual(snapXmin, entry.snapXmin) {
				// Cold folder miss: let standard queryCatalogItems populate folderLeafCache.
				return ItemResult{}, false, nil
			}
			unplayed := 0
			for _, leafID := range entry.leafIDs {
				if _, isPlayed := playedSet[leafID]; !isPlayed {
					unplayed++
				}
			}
			ud := *item.UserData
			ud.PlaybackPositionTicks = 0
			ud.PlayCount = 0
			ud.LastPlayedDate = nil
			ud.Played = len(entry.leafIDs) > 0 && unplayed == 0
			unplayedCopy := unplayed
			ud.UnplayedItemCount = &unplayedCopy
			item.UserData = &ud
		}
	}

	if catEpoch > 0 && noThemesExtras {
		s.browseCache.observeAndPromoteFlags(beforeObserved, catEpoch, cleanSnap)
		if isCountCacheable && !useCachedCount && (len(items) > 0 || query.StartIndex == 0) {
			s.browseCache.promoteCount(beforeObserved, catEpoch, cleanSnap, countKey, totalCount)
		}
	}

	return ItemResult{Items: items, TotalRecordCount: totalCount}, true, nil
}

// singleQueryItemColumns projects aliased browse columns from items i.
func singleQueryItemColumns(query Query, scopedColumns string, scope libraryAccess) string {
	mediaCol := browseItemMediaColumn
	if query.Projection.MediaSummaryOnly {
		mediaCol = browseSummaryMediaColumn
	}
	entitiesCol := "NULL::jsonb"
	albumCountCol := "NULL::bigint"
	albumCol := "NULL::jsonb"
	tvParentsCol := "NULL::jsonb"
	if strings.Contains(scopedColumns, "item_entities") {
		entitiesCol = itemEntitiesMusicOnlyColumn
	}
	if strings.Contains(scopedColumns, "MusicAlbum") && !strings.Contains(scopedColumns, "NULL::bigint") {
		albumCountCol = scope.scopeSQL(itemAlbumChildCountColumn)
	}
	if strings.Contains(scopedColumns, "album_ancestors") {
		albumCol = scope.scopeSQL(itemAlbumColumn)
	}
	if strings.Contains(scopedColumns, "tv_parent") {
		tvParentsCol = scope.scopeSQL(itemTVParentsColumn)
	}
	return `i.id, i.library_id, COALESCE(i.parent_id, '') AS parent_id, i.name,
		i.sort_name, i.type, i.path, i.overview,
		i.is_folder, i.index_number, i.parent_index_number, i.created_at,
		` + mediaCol + ` AS item_media,
		` + itemProjectedMetadataColumn + ` AS item_metadata,
		` + entitiesCol + ` AS item_entities,
		` + albumCountCol + ` AS item_album_count,
		` + albumCol + ` AS item_album,
		` + tvParentsCol + ` AS item_tv_parents`
}

// singleQueryCoalescedRowAliasColumns coalesces nullable LEFT JOIN columns for Go scan targets.
func singleQueryCoalescedRowAliasColumns(alias string) string {
	return `COALESCE(` + alias + `.id, ''), COALESCE(` + alias + `.library_id, ''), COALESCE(` + alias + `.parent_id, ''), COALESCE(` + alias + `.name, ''),
		COALESCE(` + alias + `.sort_name, ''), COALESCE(` + alias + `.type, ''), COALESCE(` + alias + `.path, ''), COALESCE(` + alias + `.overview, ''),
		COALESCE(` + alias + `.is_folder, false), COALESCE(` + alias + `.index_number, 0), COALESCE(` + alias + `.parent_index_number, 0),
		COALESCE(` + alias + `.created_at, 'epoch'::timestamptz),
		` + alias + `.item_media, ` + alias + `.item_metadata, ` + alias + `.item_entities,
		` + alias + `.item_album_count, ` + alias + `.item_album, ` + alias + `.item_tv_parents`
}
