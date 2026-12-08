package library

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A BoxSet batch and collection membership mutations share the catalog owner.
// Keeping that transaction through user-data commit prevents its selected graph
// from changing between member locks and the returned aggregate. Ordinary media
// and physical folders retain the existing independent state transaction path.
func (s *Store) beginPlayedStateWrite(ctx context.Context, subject Subject, itemID string) (pgx.Tx, libraryAccess, error) {
	if strings.TrimSpace(itemID) == "" || strings.ContainsRune(itemID, '\x00') {
		return nil, libraryAccess{}, ErrInvalidInput
	}
	if s == nil || s.pool == nil {
		return s.beginSubjectStateWrite(ctx, subject, false)
	}
	var kind string
	err := poolQueryRowCached(ctx, s.pool, `SELECT kind FROM media_collections WHERE item_id=$1`, itemID).Scan(&kind)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, libraryAccess{}, err
	}
	if kind != BoxSetKind {
		return s.beginSubjectStateWrite(ctx, subject, false)
	}
	tx, access, err := s.beginCollectionWriteWithScope(ctx, subject, itemID, nil, true)
	if err != nil {
		return nil, libraryAccess{}, err
	}
	if subject.ApplicationCredentialID != "" {
		access = unrestrictedLibraryAccess()
		access.userID = subject.UserID
	}
	return tx, access, nil
}

// The stable root/item/library tuple gives collection graphs set semantics.
// Duplicate entry IDs and overlapping album/series references never multiply
// a media item's personal playback state. UNION also terminates corrupt cycles.
func collectionUserDataDescendantsSQL(rootQuery string, access libraryAccess) string {
	return collectionUserDataDescendantsSQLWithParameters(rootQuery, access, nil)
}

func collectionUserDataDescendantsSQLWithParameters(rootQuery string, access libraryAccess, parameters *policySQLParameters) string {
	ordinaryRoot := access.ordinarySQLWithParameters("root_item", parameters)
	ordinaryChild := access.ordinarySQLWithParameters("child", parameters)
	return `WITH RECURSIVE roots AS (` + rootQuery + `), collection_userdata_descendants AS (
		SELECT roots.id AS root_id,roots.id AS item_id,roots.library_id,root_item.type,root_item.is_folder
		FROM roots JOIN items root_item ON root_item.id=roots.id AND root_item.library_id=roots.library_id
		WHERE ` + ordinaryRoot + `
		UNION
		SELECT walk.root_id,child.id,child.library_id,child.type,child.is_folder
		FROM collection_userdata_descendants walk
		JOIN LATERAL (
			SELECT physical.id FROM items physical
			WHERE walk.type NOT IN ('Playlist','BoxSet')
				AND physical.parent_id=walk.item_id AND physical.library_id=walk.library_id
			UNION ALL
			SELECT membership.item_id FROM media_collection_entries membership
			WHERE walk.type IN ('Playlist','BoxSet')
				AND membership.collection_id=walk.item_id
		) relationship ON true JOIN items child ON child.id=relationship.id
		WHERE walk.is_folder AND ` + ordinaryChild + `
	) `
}

func collectionUserDataCountsSQL(rootQuery string, userParameter int, access libraryAccess) string {
	// Recursive UNION already deduplicates each root/item/library tuple, and
	// child authorization/type/folder flags were already verified when each
	// descendant entered the CTE. A NULL leaf must still contribute zero.
	return collectionUserDataDescendantsSQL(rootQuery, access) + fmt.Sprintf(`SELECT roots.id,
		count(descendant.item_id) FILTER (WHERE descendant.item_id<>roots.id AND NOT descendant.is_folder AND descendant.type IN (`+userDataPlayableTypesSQL+`)) AS total_count,
		count(descendant.item_id) FILTER (WHERE descendant.item_id<>roots.id AND NOT descendant.is_folder AND descendant.type IN (`+userDataPlayableTypesSQL+`) AND NOT COALESCE(user_data.played,false)) AS unplayed_count
		FROM roots LEFT JOIN collection_userdata_descendants descendant ON descendant.root_id=roots.id
		LEFT JOIN user_item_data user_data ON user_data.item_id=descendant.item_id AND user_data.user_id=$%d::text
			AND descendant.item_id<>roots.id AND NOT descendant.is_folder AND descendant.type IN (`+userDataPlayableTypesSQL+`)
		GROUP BY roots.id`, userParameter)
}

func deriveCollectionUserData(ctx context.Context, tx pgx.Tx, cacheStmt bool, userID string, data map[string]UserData, access libraryAccess) error {
	ids := make([]string, 0, len(data))
	for id := range data {
		ids = append(ids, id)
	}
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
	rootQuery := `SELECT i.id,i.library_id FROM items i WHERE i.id=ANY($1::text[])
		AND i.is_folder AND i.type IN ('Playlist','BoxSet') AND ` + access.ordinarySQLWithParameters("i", policyParams)
	ordinaryChild := access.ordinarySQLWithParameters("child", policyParams)
	// Single-scan batch collection user-data aggregation:
	// 1. Scan root collection entries ONCE and verify distinct target items ONCE.
	// 2. For flat playlists (zero folder entries), sub_folders/sub_edges are empty
	//    and zero recursive expansions occur.
	// 3. For nested BoxSets/albums, expand each distinct subfolder ONCE across all
	//    roots, then walk (root_id, item_id) purely in memory and aggregate per
	//    root_id before joining back to roots.
	statement := `WITH RECURSIVE roots AS (` + rootQuery + `), root_entries AS MATERIALIZED (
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
	) SELECT roots.id,
		COALESCE(rt.total_count, 0) AS total_count,
		COALESCE(rt.unplayed_count, 0) AS unplayed_count
		FROM roots LEFT JOIN root_totals rt ON rt.root_id=roots.id`
	rows, err := txQueryCached(ctx, tx, cacheStmt && access.hasShareableParameterizedPolicySQL(), statement, args...)
	if err != nil {
		return fmt.Errorf("query collection user data: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var total, unplayed int
		if err := rows.Scan(&id, &total, &unplayed); err != nil {
			return fmt.Errorf("scan collection user data: %w", err)
		}
		applyFolderUserData(data, id, total, unplayed)
	}
	return rows.Err()
}

func lockCollectionPlayedTargets(ctx context.Context, tx pgx.Tx, root stateItem, access libraryAccess) ([]string, error) {
	rootQuery := `SELECT i.id,i.library_id FROM items i WHERE i.id=$1 AND i.library_id=$2 AND ` + access.ordinarySQL("i")
	statement := collectionUserDataDescendantsSQL(rootQuery, access) + `SELECT i.id FROM collection_userdata_descendants target
		JOIN items i ON i.id=target.item_id AND i.library_id=target.library_id
		WHERE i.type IN (` + userDataFolderTypesSQL + `) AND ` + access.ordinarySQL("i") + ` ORDER BY i.id FOR SHARE OF i`
	rows, err := tx.Query(ctx, statement, root.id, root.libraryID)
	if err != nil {
		return nil, fmt.Errorf("lock played collection members: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// Metadata classification may have changed while an item lock was pending.
	// Recheck every unique media identity under the already locked authority.
	var visible int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM items i WHERE i.id=ANY($1::text[]) AND `+access.ordinarySQL("i"), ids).Scan(&visible); err != nil {
		return nil, err
	}
	if visible == 0 || visible != len(ids) {
		return nil, ErrNotFound
	}
	return ids, nil
}
