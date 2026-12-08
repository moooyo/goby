package library

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *Store) CollectionItems(ctx context.Context, subject Subject, id, kind string, start, limit int, projections ...QueryProjection) (ItemResult, error) {
	if !validCollectionID(id) || !validCollectionKind(kind) || start < 0 || limit < 0 || limit > 1000 {
		return ItemResult{}, ErrInvalidInput
	}
	if limit == 0 {
		limit = 100
	}
	tx, access, err := s.beginCollectionRead(ctx, subject)
	if err != nil {
		return ItemResult{}, err
	}
	defer rollback(tx)
	collection, err := readCollection(ctx, tx, access, id, kind, false)
	if err != nil {
		return ItemResult{}, err
	}
	query := Query{UserID: subject.UserID, ApplicationCredentialID: subject.ApplicationCredentialID, ParentID: id, StartIndex: start, Limit: limit}
	if len(projections) != 0 {
		query.Projection = projections[0]
	}
	result, err := queryCollectionMembers(ctx, tx, query, access, collection, false, usePoolCachedStatement(s.pool))
	if err != nil {
		return ItemResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ItemResult{}, err
	}
	return result, nil
}

// queryCollectionItems shares the caller's read snapshot and accepts the same
// filters as normal Items queries. A playlist result counts ordered entries,
// including repeated media identities; pagination therefore preserves repeats.
func queryCollectionItems(ctx context.Context, tx pgx.Tx, query Query, access libraryAccess, countOnly, cacheStmt bool) (ItemResult, bool, error) {
	if query.ParentID == "" || access.noCollections {
		return ItemResult{}, false, nil
	}
	if !validCollectionID(query.ParentID) {
		return ItemResult{}, false, nil
	}
	parameters := &policySQLParameters{arguments: []any{query.ParentID}}
	statement := `SELECT c.kind,
		(i.id IS NOT NULL AND ` + access.itemPolicySQLWithParameters("i", parameters) + `) AS authorized,
		COALESCE(i.id,''), COALESCE(i.name,''), COALESCE(i.parent_id,''),
		c.owner_id, c.media_type, c.is_public, c.is_locked
		FROM media_collections c
		LEFT JOIN items i ON i.id = c.item_id
		WHERE c.item_id = $1`
	var (
		collection CollectionInfo
		authorized bool
	)
	cacheProbe := cacheStmt && access.hasShareableParameterizedPolicySQL()
	err := txQueryRowCached(ctx, tx, cacheProbe, statement, parameters.arguments...).
		Scan(&collection.Kind, &authorized, &collection.ID, &collection.Name, &collection.ParentID,
			&collection.OwnerID, &collection.MediaType, &collection.IsPublic, &collection.IsLocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ItemResult{}, false, nil
	}
	if err != nil {
		return ItemResult{}, true, err
	}
	if !authorized || !validCollectionKind(collection.Kind) || !collectionFeatureAllowed(access, collection.Kind) {
		return ItemResult{}, true, ErrNotFound
	}
	collection.Shares = []CollectionShare{}
	result, err := queryCollectionMembers(ctx, tx, query, access, collection, countOnly, cacheStmt)
	return result, true, err
}

// queryCollectionMembers reuses a parent authorized in the caller's current
// read snapshot. Member visibility and response projections remain independent.
func queryCollectionMembers(ctx context.Context, tx pgx.Tx, query Query, access libraryAccess, collection CollectionInfo, countOnly, cacheStmt bool) (ItemResult, error) {
	memberQuery := query
	memberQuery.ParentID = ""
	memberQuery.Recursive = true
	prefix, filter, args := itemQuerySQL(memberQuery, access, "")
	var policyParams *policySQLParameters
	if access.hasShareableParameterizedPolicySQL() && !access.administrator && !access.noCollections {
		// itemQuerySQL already bound access.userID as $1::text when shareable.
		policyParams = &policySQLParameters{
			positions: map[string]string{"user": "$1::text"},
		}
	}
	args = append(args, collection.ID)
	containerParameter := fmt.Sprintf("$%d", len(args))
	from := " FROM media_collection_entries e JOIN items i ON i.id=e.item_id WHERE " + filter + " AND e.collection_id=" + containerParameter
	recursiveBoxSet := collection.Kind == BoxSetKind && query.Recursive
	if recursiveBoxSet {
		// UNION bounds both corrupt physical cycles and repeated membership.
		// Collection edges remain references; they never rewrite source parents.
		// Carrying (library_id, type, is_folder) avoids re-joining items for
		// ancestors and skips expanding non-folder leaves.
		ordinarySeed := access.ordinarySQLWithParameters("i", policyParams)
		ordinaryChild := access.ordinarySQLWithParameters("child", policyParams)
		descendantsCTE := `collection_descendants AS (
			SELECT i.id, i.library_id, i.type, i.is_folder
			FROM media_collection_entries seed JOIN items i ON i.id=seed.item_id
			WHERE seed.collection_id=` + containerParameter + ` AND ` + ordinarySeed + `
			UNION
			SELECT child.id, child.library_id, child.type, child.is_folder
			FROM collection_descendants descendant
			JOIN LATERAL (
				SELECT physical.id FROM items physical
				WHERE descendant.type NOT IN ('Playlist','BoxSet')
					AND physical.parent_id=descendant.id AND physical.library_id=descendant.library_id
				UNION ALL
				SELECT nested.item_id FROM media_collection_entries nested
				WHERE descendant.type IN ('Playlist','BoxSet')
					AND nested.collection_id=descendant.id
			) relationship ON true
			JOIN items child ON child.id=relationship.id
			WHERE descendant.is_folder AND child.id<>` + containerParameter + ` AND ` + ordinaryChild + `
		)`
		prefix = appendItemQueryCTE(prefix, descendantsCTE)
		from = ` FROM (SELECT id AS item_id,0::bigint AS id,0::integer AS position FROM collection_descendants) e JOIN items i ON i.id=e.item_id WHERE ` + filter
	}
	cacheQuery := cacheStmt && access.hasShareableParameterizedPolicySQL() && queryHasCacheableShape(memberQuery)
	result := ItemResult{Items: []Item{}}
	if countOnly {
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*)"+from, args...).Scan(&result.TotalRecordCount); err != nil {
			return ItemResult{}, err
		}
		return result, nil
	}
	countArgLen := len(args)
	order := "e.position,e.id"
	if recursiveBoxSet {
		order = "i.sort_name,i.id"
	}
	if strings.TrimSpace(query.SortBy) != "" {
		userOrderParameter := 0
		if itemSortUsesUserData(query.SortBy) {
			args = append(args, query.UserID)
			userOrderParameter = len(args)
		}
		order = itemOrderSQL(query, userOrderParameter) + ", e.position,e.id"
	}
	args = append(args, query.Limit, query.StartIndex)
	pagination := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	selected := `selected_page AS MATERIALIZED (
		SELECT item_id, entry_id, total_count, row_number() OVER () AS page_ord FROM (
			SELECT i.id AS item_id, e.id::text AS entry_id, count(*) OVER () AS total_count` + from + ` ORDER BY ` + access.scopeSQLWithParameters(order, policyParams) + pagination + `
		) ordered_page
	)`
	pageSQL := appendItemQueryCTE(prefix, selected) + `SELECT ` + access.scopeSQLWithParameters(itemQueryColumns(query), policyParams) + `, page.entry_id, page.total_count
		FROM selected_page page JOIN items i ON i.id=page.item_id ORDER BY page.page_ord`
	rows, err := txQueryCached(ctx, tx, cacheQuery, pageSQL, args...)
	if err != nil {
		return ItemResult{}, err
	}
	for rows.Next() {
		var entryID string
		var totalCount int
		item, err := scanItem(rows, &entryID, &totalCount)
		if err != nil {
			rows.Close()
			return ItemResult{}, err
		}
		result.TotalRecordCount = totalCount
		item.CanPlay = access.canPlay
		if collection.Kind == PlaylistKind {
			item.PlaylistItemID = entryID
		}
		result.Items = append(result.Items, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return ItemResult{}, err
	}
	if len(result.Items) == 0 && query.StartIndex > 0 {
		if err := txQueryRowCached(ctx, tx, cacheQuery, prefix+"SELECT count(*)"+from, args[:countArgLen]...).Scan(&result.TotalRecordCount); err != nil {
			return ItemResult{}, err
		}
	}
	if !query.Projection.UserDataDisabled {
		if err := attachUserDataCached(ctx, tx, cacheStmt, query.UserID, result.Items, access); err != nil {
			return ItemResult{}, err
		}
	}
	if !query.Projection.SubtitlesDisabled {
		if err := attachCatalogSubtitles(ctx, tx, cacheStmt, result.Items); err != nil {
			return ItemResult{}, err
		}
	}
	if err := attachCollectionInfoCachedWithOptions(ctx, tx, cacheStmt, access, result.Items, query.Projection.CollectionSharesDisabled); err != nil {
		return ItemResult{}, err
	}
	return result, nil
}

// collectionMembershipCTE selects containers that contain requested media by
// expanding requested folders top-down once per query instead of running a
// correlated upward ancestor walk per collection entry.
func collectionMembershipCTE(prefix, alias string, listIDs []string, access libraryAccess, args []any, policyParams *policySQLParameters) (string, string, []any) {
	if len(listIDs) == 0 {
		return prefix, "true", args
	}
	args = append(args, listIDs)
	listParam := fmt.Sprintf("$%d::text[]", len(args))
	ordinaryReq := access.ordinarySQLWithParameters("req", policyParams)
	ordinaryMember := access.ordinarySQLWithParameters("membership_item", policyParams)
	ordinaryChild := access.ordinaryItemVisibilitySQL("child")
	cte := `list_item_targets AS (
		SELECT req.id, req.library_id, req.is_folder
		FROM items req
		WHERE req.id = ANY(` + listParam + `) AND ` + ordinaryReq + `
		UNION
		SELECT child.id, child.library_id, child.is_folder
		FROM list_item_targets anc
		JOIN items child ON child.parent_id = anc.id AND child.library_id = anc.library_id
		WHERE anc.is_folder AND ` + ordinaryChild + `
	), collection_membership_matches AS MATERIALIZED (
		SELECT DISTINCT membership.collection_id
		FROM list_item_targets target
		JOIN items membership_item ON membership_item.id = target.id
		JOIN media_collection_entries membership ON membership.item_id = membership_item.id
		WHERE ` + ordinaryMember + `
	)`
	prefix = appendItemQueryCTE(prefix, cte)
	return prefix, alias + `.id IN (SELECT collection_id FROM collection_membership_matches)`, args
}

// attachCollectionInfo leaves the stable scanItem column contract unchanged.
// Call it in the same subject snapshot as the item list or item detail lookup.
func attachCollectionInfo(ctx context.Context, tx pgx.Tx, access libraryAccess, items []Item) error {
	return attachCollectionInfoCached(ctx, tx, false, access, items)
}

func attachCollectionInfoCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, access libraryAccess, items []Item) error {
	return attachCollectionInfoCachedWithOptions(ctx, tx, cacheStmt, access, items, false)
}

func attachCollectionInfoCachedWithOptions(ctx context.Context, tx pgx.Tx, cacheStmt bool, access libraryAccess, items []Item, sharesDisabled bool) error {
	return attachCollectionInfoAndUserData(ctx, tx, cacheStmt, "", access, items, sharesDisabled, false)
}

// attachCollectionInfoAndUserData loads collection metadata, direct visible
// member counts (ItemCount), and—when deriveUserData is true—derived folder
// playback counts (total/unplayed) in ONE single cached SQL statement instead
// of three separate queries scanning media_collection_entries and items twice.
func attachCollectionInfoAndUserData(ctx context.Context, tx pgx.Tx, cacheStmt bool, userID string, access libraryAccess, items []Item, sharesDisabled, deriveUserData bool) error {
	ids := make([]string, 0)
	seen := make(map[string]bool)
	for _, item := range items {
		if !validCollectionKind(item.Type) {
			continue
		}
		if !validCollectionID(item.ID) {
			return ErrInvalidInput
		}
		if !collectionFeatureAllowed(access, item.Type) {
			return ErrNotFound
		}
		if !seen[item.ID] {
			ids = append(ids, item.ID)
			seen[item.ID] = true
		}
	}
	if len(ids) == 0 {
		return attachCollectionFolderInfo(ctx, tx, items)
	}
	cacheQuery := cacheStmt && access.hasShareableParameterizedPolicySQL()
	infos := make(map[string]*CollectionInfo, len(ids))
	managedIDs := make([]string, 0, len(ids))

	if deriveUserData && userID != "" {
		args := []any{ids, userID}
		var policyParams *policySQLParameters
		if access.hasShareableParameterizedPolicySQL() && !access.administrator && !access.noCollections {
			if access.userID == userID {
				policyParams = &policySQLParameters{
					positions: map[string]string{"user": "$2::text"},
				}
			} else {
				args = append(args, access.userID)
				policyParams = &policySQLParameters{
					positions: map[string]string{"user": "$3::text"},
				}
			}
		}
		rootPolicy := access.itemPolicySQLWithParameters("i", policyParams)
		rootOrdinary := access.ordinarySQLWithParameters("i", policyParams)
		ordinaryChild := access.ordinarySQLWithParameters("child", policyParams)
		statement := `WITH RECURSIVE roots AS MATERIALIZED (
			SELECT i.id, i.library_id, i.name, COALESCE(i.parent_id,'') AS parent_id,
				c.owner_id, c.kind, c.media_type, c.is_public, c.is_locked,
				(i.is_folder AND i.type IN ('Playlist','BoxSet') AND ` + rootOrdinary + `) AS can_derive
			FROM items i JOIN media_collections c ON c.item_id=i.id
			WHERE i.id=ANY($1::text[]) AND ` + rootPolicy + `
		), root_entries AS MATERIALIZED (
			SELECT e.collection_id AS root_id, e.item_id
			FROM media_collection_entries e
			WHERE e.collection_id IN (SELECT id FROM roots)
		), root_visible AS MATERIALIZED (
			SELECT child.id, child.library_id, child.type, child.is_folder,
				(NOT child.is_folder AND child.type IN (` + userDataPlayableTypesSQL + `)) AS is_playable,
				(NOT child.is_folder AND child.type IN (` + userDataPlayableTypesSQL + `) AND COALESCE(up.played, false)) AS is_played
			FROM (SELECT DISTINCT item_id FROM root_entries) d
			JOIN items child ON child.id=d.item_id
			LEFT JOIN user_item_data up ON up.user_id=$2::text AND up.item_id=child.id
			WHERE ` + ordinaryChild + `
		), direct_counts AS (
			SELECT re.root_id, count(*) AS item_count
			FROM root_entries re
			JOIN root_visible rv ON rv.id=re.item_id
			GROUP BY re.root_id
		), has_subfolders AS MATERIALIZED (
			SELECT EXISTS(SELECT 1 FROM root_visible WHERE is_folder) AS any_folder
		), sub_folders AS (
			SELECT rv.id AS item_id, rv.library_id, rv.type
			FROM root_visible rv
			WHERE (SELECT any_folder FROM has_subfolders) AND rv.is_folder
			UNION
			SELECT child.id, child.library_id, child.type
			FROM sub_folders sf
			JOIN LATERAL (
				SELECT physical.id FROM items physical
				WHERE sf.type NOT IN ('Playlist','BoxSet')
					AND physical.parent_id=sf.item_id AND physical.library_id=sf.library_id AND physical.is_folder
				UNION ALL
				SELECT membership.item_id FROM media_collection_entries membership
				WHERE sf.type IN ('Playlist','BoxSet')
					AND membership.collection_id=sf.item_id
			) relationship ON true
			JOIN items child ON child.id=relationship.id
			WHERE child.is_folder AND ` + ordinaryChild + `
		), sub_raw_edges AS MATERIALIZED (
			SELECT sf.item_id AS parent_id, relationship.child_id
			FROM sub_folders sf
			JOIN LATERAL (
				SELECT physical.id AS child_id FROM items physical
				WHERE sf.type NOT IN ('Playlist','BoxSet')
					AND physical.parent_id=sf.item_id AND physical.library_id=sf.library_id
				UNION ALL
				SELECT membership.item_id AS child_id FROM media_collection_entries membership
				WHERE sf.type IN ('Playlist','BoxSet')
					AND membership.collection_id=sf.item_id
			) relationship ON true
			WHERE (SELECT any_folder FROM has_subfolders)
		), sub_visible AS MATERIALIZED (
			SELECT child.id, child.is_folder,
				(NOT child.is_folder AND child.type IN (` + userDataPlayableTypesSQL + `)) AS is_playable,
				(NOT child.is_folder AND child.type IN (` + userDataPlayableTypesSQL + `) AND COALESCE(up.played, false)) AS is_played
			FROM (SELECT DISTINCT child_id FROM sub_raw_edges) d
			JOIN items child ON child.id=d.child_id
			LEFT JOIN user_item_data up ON up.user_id=$2::text AND up.item_id=child.id
			WHERE (SELECT any_folder FROM has_subfolders) AND ` + ordinaryChild + `
		), sub_edges AS MATERIALIZED (
			SELECT DISTINCT sre.parent_id, sv.id AS child_id, sv.is_folder, sv.is_playable, sv.is_played
			FROM sub_raw_edges sre
			JOIN sub_visible sv ON sv.id=sre.child_id
			WHERE (SELECT any_folder FROM has_subfolders)
		), collection_userdata_descendants AS (
			SELECT re.root_id, rv.id AS item_id, rv.is_folder, rv.is_playable, rv.is_played
			FROM root_entries re
			JOIN root_visible rv ON rv.id=re.item_id
			WHERE (SELECT any_folder FROM has_subfolders)
			UNION
			SELECT walk.root_id, se.child_id, se.is_folder, se.is_playable, se.is_played
			FROM collection_userdata_descendants walk
			JOIN sub_edges se ON se.parent_id=walk.item_id
			WHERE walk.is_folder
		), playable_descendants AS (
			SELECT DISTINCT re.root_id, rv.id AS item_id, rv.is_played
			FROM root_entries re
			JOIN root_visible rv ON rv.id=re.item_id
			WHERE NOT (SELECT any_folder FROM has_subfolders) AND rv.is_playable AND rv.id<>re.root_id
			UNION ALL
			SELECT d.root_id, d.item_id, d.is_played
			FROM collection_userdata_descendants d
			WHERE (SELECT any_folder FROM has_subfolders) AND d.is_playable AND d.item_id<>d.root_id
		), root_totals AS (
			SELECT d.root_id,
				count(*) AS total_count,
				count(*) FILTER (WHERE NOT d.is_played) AS unplayed_count
			FROM playable_descendants d
			GROUP BY d.root_id
		) SELECT r.id, r.name, r.parent_id, r.owner_id, r.kind, r.media_type, r.is_public, r.is_locked,
			COALESCE(dc.item_count, 0),
			r.can_derive,
			COALESCE(rt.total_count, 0),
			COALESCE(rt.unplayed_count, 0)
		FROM roots r
		LEFT JOIN direct_counts dc ON dc.root_id=r.id
		LEFT JOIN root_totals rt ON rt.root_id=r.id`
		rows, err := txQueryCached(ctx, tx, cacheQuery, statement, args...)
		if err != nil {
			return fmt.Errorf("read collections with user data: %w", err)
		}
		type derivedCounts struct {
			canDerive bool
			total     int
			unplayed  int
		}
		derivedByID := make(map[string]derivedCounts, len(ids))
		for rows.Next() {
			info := &CollectionInfo{Shares: []CollectionShare{}}
			var dc derivedCounts
			if err := rows.Scan(&info.ID, &info.Name, &info.ParentID, &info.OwnerID, &info.Kind, &info.MediaType, &info.IsPublic, &info.IsLocked,
				&info.ItemCount, &dc.canDerive, &dc.total, &dc.unplayed); err != nil {
				rows.Close()
				return fmt.Errorf("scan collection with user data: %w", err)
			}
			infos[info.ID] = info
			derivedByID[info.ID] = dc
			if collectionOwner(access, *info) {
				managedIDs = append(managedIDs, info.ID)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("read collections with user data: %w", err)
		}
		for index := range items {
			item := &items[index]
			if !validCollectionKind(item.Type) {
				continue
			}
			if infos[item.ID] == nil || infos[item.ID].Kind != item.Type {
				return ErrNotFound
			}
			if dc := derivedByID[item.ID]; dc.canDerive && item.UserData != nil {
				ud := *item.UserData
				ud.ItemID = item.ID
				ud.PlaybackPositionTicks = 0
				ud.PlayCount = 0
				ud.LastPlayedDate = nil
				ud.Played = dc.total > 0 && dc.unplayed == 0
				unplayedCopy := dc.unplayed
				ud.UnplayedItemCount = &unplayedCopy
				item.UserData = &ud
			}
		}
	} else {
		metaParams := &policySQLParameters{arguments: []any{ids}}
		rows, err := txQueryCached(ctx, tx, cacheQuery, `SELECT i.id,i.name,COALESCE(i.parent_id,''),c.owner_id,c.kind,c.media_type,c.is_public,c.is_locked
			FROM items i JOIN media_collections c ON c.item_id=i.id
			WHERE i.id=ANY($1::text[]) AND `+access.itemPolicySQLWithParameters("i", metaParams), metaParams.arguments...)
		if err != nil {
			return fmt.Errorf("read collections: %w", err)
		}
		for rows.Next() {
			info := &CollectionInfo{Shares: []CollectionShare{}}
			if err := rows.Scan(&info.ID, &info.Name, &info.ParentID, &info.OwnerID, &info.Kind, &info.MediaType, &info.IsPublic, &info.IsLocked); err != nil {
				rows.Close()
				return fmt.Errorf("read collections: %w", err)
			}
			infos[info.ID] = info
			if collectionOwner(access, *info) {
				managedIDs = append(managedIDs, info.ID)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("read collections: %w", err)
		}
		for _, item := range items {
			if validCollectionKind(item.Type) && (infos[item.ID] == nil || infos[item.ID].Kind != item.Type) {
				return ErrNotFound
			}
		}
		countParams := &policySQLParameters{arguments: []any{ids}}
		rows, err = txQueryCached(ctx, tx, cacheQuery, `WITH entries AS MATERIALIZED (
			SELECT e.collection_id,e.item_id FROM media_collection_entries e WHERE e.collection_id=ANY($1::text[])
		), visible_items AS (
			SELECT i.id FROM (SELECT DISTINCT item_id FROM entries) d JOIN items i ON i.id=d.item_id
			WHERE `+access.ordinarySQLWithParameters("i", countParams)+`
		) SELECT e.collection_id,count(*) FROM entries e JOIN visible_items v ON v.id=e.item_id GROUP BY e.collection_id`, countParams.arguments...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var count int
			if err := rows.Scan(&id, &count); err != nil {
				rows.Close()
				return err
			}
			infos[id].ItemCount = count
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	// Only owners and administrators may see sharing rosters. Limit the batch
	// itself so public and shared readers never load that management data.
	if !sharesDisabled && len(managedIDs) != 0 {
		rows, err := txQueryCached(ctx, tx, cacheStmt, `SELECT collection_id,user_id,can_edit FROM media_collection_shares
			WHERE collection_id=ANY($1::text[]) ORDER BY collection_id,user_id`, managedIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var share CollectionShare
			if err := rows.Scan(&id, &share.UserID, &share.CanEdit); err != nil {
				rows.Close()
				return err
			}
			infos[id].Shares = append(infos[id].Shares, share)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	for index := range items {
		item := &items[index]
		if !validCollectionKind(item.Type) {
			continue
		}
		// A repeated playlist entry retains its own user-state projection and
		// position even though the collection metadata was loaded only once.
		info := *infos[item.ID]
		item.Collection = &info
		item.Collection.UserData = item.UserData
		count := info.ItemCount
		item.ChildCount = &count
	}
	return attachCollectionFolderInfo(ctx, tx, items)
}

func attachCollectionFolderInfo(ctx context.Context, tx pgx.Tx, items []Item) error {
	ids := make([]string, 0)
	seen := make(map[string]bool)
	for _, item := range items {
		if item.Type == "CollectionFolder" && !seen[item.LibraryID] {
			ids = append(ids, item.LibraryID)
			seen[item.LibraryID] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id,collection_type FROM libraries WHERE id=ANY($1::text[]) AND id<>$2`, ids, collectionLibraryID)
	if err != nil {
		return err
	}
	types := make(map[string]string, len(ids))
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			rows.Close()
			return err
		}
		types[id] = kind
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for index := range items {
		item := &items[index]
		if item.Type == "CollectionFolder" {
			kind, exists := types[item.LibraryID]
			if !exists {
				return ErrNotFound
			}
			item.CollectionType = kind
		}
	}
	return nil
}
