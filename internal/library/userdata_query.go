package library

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

const minimumResumeDurationTicks = 120 * media.TicksPerSecond

const userDataPhysicalTypesSQL = `'Movie', 'Series', 'Season', 'Episode', 'Video', 'Audio', 'MusicVideo', 'MusicAlbum', 'MusicArtist'`
const userDataFolderTypesSQL = userDataPhysicalTypesSQL + `, 'Playlist', 'BoxSet'`
const userDataPlayableTypesSQL = `'Movie', 'Episode', 'Video', 'Audio', 'MusicVideo'`

// QueryResume returns playable resume positions ordered by the user's last play.
func (s *Store) QueryResume(ctx context.Context, query Query) (ItemResult, error) {
	query.Recursive = true
	query.Resumable = true
	// Resume ordering is fixed; ordinary item queries retain their explicit sort.
	query.SortBy = "SortName"
	query.SortOrder = "Ascending"
	return s.queryItems(ctx, query, true)
}

const attachUserDataBatchSQL = "SELECT " + userDataColumns + ` FROM user_item_data
	WHERE user_id = $1 AND item_id = ANY($2::text[])`

// attachUserData loads one user's data for items already filtered by the caller's
// ACL query. Stored state and folder summaries use batched reads in that transaction.
func attachUserData(ctx context.Context, tx pgx.Tx, userID string, items []Item, scopes ...libraryAccess) error {
	return attachUserDataCached(ctx, tx, false, userID, items, scopes...)
}

func attachUserDataCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, userID string, items []Item, scopes ...libraryAccess) error {
	if userID == "" {
		for index := range items {
			items[index].UserData = nil
		}
		return nil
	}
	ids := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for index := range items {
		items[index].UserData = nil
		if items[index].ExpectedEpisode != nil || !supportsUserData(items[index].Type) || seen[items[index].ID] {
			continue
		}
		seen[items[index].ID] = true
		ids = append(ids, items[index].ID)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := txQueryCached(ctx, tx, cacheStmt, attachUserDataBatchSQL, userID, ids)
	if err != nil {
		return fmt.Errorf("query item user data: %w", err)
	}
	defer rows.Close()
	stored := make(map[string]UserData, len(ids))
	for _, id := range ids {
		stored[id] = UserData{ItemID: id}
	}
	for rows.Next() {
		data, err := scanUserData(rows)
		if err != nil {
			return fmt.Errorf("scan item user data: %w", err)
		}
		stored[data.ItemID] = data
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read item user data: %w", err)
	}
	rows.Close()
	// The caller already read these item kinds in this transaction's snapshot.
	// Leaf-only pages need no recursive folder or collection summaries.
	var physicalFolders, collectionFolders map[string]UserData
	for _, item := range items {
		if item.ExpectedEpisode != nil || !item.IsFolder || !supportsUserData(item.Type) {
			continue
		}
		if validCollectionKind(item.Type) {
			if collectionFolders == nil {
				collectionFolders = make(map[string]UserData)
			}
			collectionFolders[item.ID] = stored[item.ID]
		} else {
			if physicalFolders == nil {
				physicalFolders = make(map[string]UserData)
			}
			physicalFolders[item.ID] = stored[item.ID]
		}
	}
	if len(physicalFolders) != 0 || len(collectionFolders) != 0 {
		if err := deriveTypedUserDataFoldersCached(ctx, tx, cacheStmt, userID, physicalFolders, collectionFolders, scopes...); err != nil {
			return err
		}
		for id, data := range physicalFolders {
			stored[id] = data
		}
		for id, data := range collectionFolders {
			stored[id] = data
		}
	}
	for index := range items {
		if items[index].ExpectedEpisode != nil || !supportsUserData(items[index].Type) {
			continue
		}
		data := stored[items[index].ID]
		data.ItemID = items[index].ID
		if data.LastPlayedDate != nil {
			date := *data.LastPlayedDate
			data.LastPlayedDate = &date
		}
		if data.UnplayedItemCount != nil {
			count := *data.UnplayedItemCount
			data.UnplayedItemCount = &count
		}
		items[index].UserData = &data
	}
	return nil
}

// deriveUserDataFolders replaces stored playback fields with the current state
// of each authorized folder's playable descendants, retaining its own favorite.
func deriveUserDataFolders(ctx context.Context, tx pgx.Tx, userID string, data map[string]UserData, scopes ...libraryAccess) error {
	return deriveTypedUserDataFolders(ctx, tx, userID, data, data, scopes...)
}

func deriveTypedUserDataFolders(ctx context.Context, tx pgx.Tx, userID string, physical, collections map[string]UserData, scopes ...libraryAccess) error {
	return deriveTypedUserDataFoldersCached(ctx, tx, false, userID, physical, collections, scopes...)
}

func deriveTypedUserDataFoldersCached(ctx context.Context, tx pgx.Tx, cacheStmt bool, userID string, physical, collections map[string]UserData, scopes ...libraryAccess) error {
	if len(physical) == 0 && len(collections) == 0 {
		return nil
	}
	var access libraryAccess
	if len(scopes) != 0 {
		// A state mutation supplies its already locked authority. An application
		// credential does not acquire the selected account's content restrictions.
		access = scopes[0]
	} else {
		var err error
		access, err = readUserLibraryAccess(ctx, tx, userID)
		if err != nil {
			return err
		}
	}
	if len(physical) != 0 {
		ids := make([]string, 0, len(physical))
		for id := range physical {
			ids = append(ids, id)
		}
		rootQuery := `SELECT i.id, i.library_id FROM items i WHERE i.id = ANY($1::text[])
			AND i.is_folder AND i.type IN (` + userDataPhysicalTypesSQL + `) AND ` + access.ordinarySQL("i")
		rows, err := txQueryCached(ctx, tx, cacheStmt && access.hasShareablePolicySQL(), folderUserDataCountsSQL(rootQuery, 2, access), ids, userID)
		if err != nil {
			return fmt.Errorf("query folder user data: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var total, unplayed int
			if err := rows.Scan(&id, &total, &unplayed); err != nil {
				return fmt.Errorf("scan folder user data: %w", err)
			}
			applyFolderUserData(physical, id, total, unplayed)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read folder user data: %w", err)
		}
		rows.Close()
	}
	if len(collections) == 0 {
		return nil
	}
	return deriveCollectionUserData(ctx, tx, userID, collections, access)
}

func applyFolderUserData(data map[string]UserData, id string, total, unplayed int) {
	value := data[id]
	value.ItemID = id
	value.PlaybackPositionTicks = 0
	value.PlayCount = 0
	value.LastPlayedDate = nil
	value.Played = total > 0 && unplayed == 0
	value.UnplayedItemCount = &unplayed
	data[id] = value
}

// A UNION of stable root/item/library identifiers terminates cycles and keeps
// overlapping requested roots independent without counting a descendant twice.
// The subsequent primary-key joins cannot multiply leaves; count their nullable
// IDs directly so an empty root still has zero playable descendants.
func folderUserDataCountsSQL(rootQuery string, userParameter int, scopes ...libraryAccess) string {
	access := unrestrictedLibraryAccess()
	if len(scopes) != 0 {
		access = scopes[0]
	}
	return fmt.Sprintf(`WITH RECURSIVE roots AS (%s), folder_descendants AS (
		SELECT roots.id AS root_id, roots.id AS item_id, roots.library_id, true AS is_folder, ''::text AS item_type FROM roots
		UNION
		SELECT parent.root_id, child.id, child.library_id, child.is_folder, child.type
		FROM folder_descendants parent JOIN items child
			ON child.parent_id = parent.item_id AND child.library_id = parent.library_id
		WHERE parent.is_folder AND `+access.ordinarySQL("child")+`
	)
	SELECT roots.id,
		count(descendant.item_id) FILTER (WHERE descendant.item_id <> roots.id AND NOT descendant.is_folder AND descendant.item_type IN (`+userDataPlayableTypesSQL+`)) AS total_count,
		count(descendant.item_id) FILTER (WHERE descendant.item_id <> roots.id AND NOT descendant.is_folder AND descendant.item_type IN (`+userDataPlayableTypesSQL+`) AND NOT COALESCE(user_data.played, false)) AS unplayed_count
	FROM roots
	LEFT JOIN folder_descendants descendant ON descendant.root_id = roots.id
	LEFT JOIN user_item_data user_data ON user_data.item_id = descendant.item_id
		AND descendant.item_id <> roots.id AND NOT descendant.is_folder AND descendant.item_type IN (`+userDataPlayableTypesSQL+`)
		AND user_data.user_id = $%d::text
	GROUP BY roots.id`, rootQuery, userParameter)
}

func itemPlayedSQL(userParameter int, scopes ...libraryAccess) string {
	folderCounts := folderUserDataCountsSQL("SELECT i.id, i.library_id", userParameter, scopes...)
	access := unrestrictedLibraryAccess()
	if len(scopes) != 0 {
		access = scopes[0]
	}
	collectionCounts := collectionUserDataCountsSQL("SELECT i.id, i.library_id", userParameter, access)
	return fmt.Sprintf(`CASE WHEN i.is_folder AND i.type IN ('Playlist','BoxSet') THEN
		(SELECT total_count > 0 AND unplayed_count = 0 FROM (%s) collection_counts)
		WHEN i.is_folder AND i.type IN (%s) THEN
		(SELECT total_count > 0 AND unplayed_count = 0 FROM (%s) folder_counts)
		ELSE EXISTS (SELECT 1 FROM user_item_data user_data
			WHERE user_data.user_id = $%d::text AND user_data.item_id = i.id AND user_data.played)
		END`, collectionCounts, userDataPhysicalTypesSQL, folderCounts, userParameter)
}

func queryMatchesOnlyLeafItems(query Query) bool {
	if query.IsFolder != nil && !*query.IsFolder {
		return true
	}
	if len(query.IncludeItemTypes) == 0 {
		return false
	}
	for _, itemType := range query.IncludeItemTypes {
		switch itemType {
		case "Movie", "Episode", "Video", "Audio":
		default:
			return false
		}
	}
	return true
}

func addUserDataConditions(query Query, conditions []string, args []any, scopes ...libraryAccess) ([]string, []any) {
	if query.IsPlayed == nil && query.IsFavorite == nil && query.IsFavoriteOrLikes == nil && query.Likes == nil && !query.Resumable {
		return conditions, args
	}
	args = append(args, query.UserID)
	userParameter := len(args)
	leafOnly := queryMatchesOnlyLeafItems(query)
	for _, flag := range []struct {
		column string
		value  *bool
	}{
		{column: "played", value: query.IsPlayed},
		{column: "is_favorite", value: query.IsFavorite},
	} {
		if flag.value == nil {
			continue
		}
		if flag.column == "played" && !leafOnly {
			args = append(args, *flag.value)
			conditions = append(conditions, fmt.Sprintf("(%s) = $%d::boolean", itemPlayedSQL(userParameter, scopes...), len(args)))
			continue
		}
		prefix := "NOT EXISTS"
		if *flag.value {
			prefix = "EXISTS"
		}
		conditions = append(conditions, fmt.Sprintf(`%s (SELECT 1 FROM user_item_data user_data
			WHERE user_data.user_id = $%d::text AND user_data.item_id = i.id AND user_data.%s)`,
			prefix, userParameter, flag.column))
	}
	if query.IsFavoriteOrLikes != nil {
		prefix := "NOT EXISTS"
		if *query.IsFavoriteOrLikes {
			prefix = "EXISTS"
		}
		conditions = append(conditions, fmt.Sprintf(`%s (SELECT 1 FROM user_item_data user_data
			WHERE user_data.user_id=$%d::text AND user_data.item_id=i.id AND (user_data.is_favorite OR user_data.likes IS TRUE))`, prefix, userParameter))
	}
	if query.Likes != nil {
		// Dislikes require an explicitly stored negative preference. Missing
		// state is neutral and must not match either Likes or Dislikes.
		args = append(args, *query.Likes)
		conditions = append(conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM user_item_data user_data
			WHERE user_data.user_id=$%d::text AND user_data.item_id=i.id AND user_data.likes=$%d::boolean)`, userParameter, len(args)))
	}
	if query.Resumable {
		// The catalog's current duration is authoritative after file replacement
		// or reprobe. Initial resume policy accepts 2% through less than 90% of
		// media lasting at least two minutes. Drive candidate selection from
		// user_item_data via a de-correlated semi-join so PostgreSQL never scans
		// the full items table, and evaluate DurationTicks once per candidate.
		conditions = append(conditions, "NOT i.is_folder", "i.media IS NOT NULL",
			fmt.Sprintf(`i.id IN (
				SELECT user_data.item_id FROM user_item_data user_data
				WHERE user_data.user_id = $%d::text
					AND user_data.playback_position_ticks > 0 AND NOT user_data.played AND NOT user_data.hide_from_resume
			)`, userParameter),
			fmt.Sprintf(`EXISTS (
				SELECT 1 FROM (SELECT CASE
					WHEN jsonb_typeof(i.media -> 'DurationTicks') = 'number'
						AND (i.media ->> 'DurationTicks') ~ '^[0-9]{1,19}$'
					THEN CASE WHEN (i.media ->> 'DurationTicks')::numeric <= 9223372036854775807
						THEN (i.media ->> 'DurationTicks')::numeric ELSE 0 END
					ELSE 0 END AS duration_ticks OFFSET 0) runtime
				JOIN user_item_data user_data ON user_data.user_id = $%d::text AND user_data.item_id = i.id
				WHERE user_data.playback_position_ticks > 0 AND NOT user_data.played AND NOT user_data.hide_from_resume
					AND runtime.duration_ticks >= %d
					AND user_data.playback_position_ticks < runtime.duration_ticks
					AND user_data.playback_position_ticks::numeric * 100 >= runtime.duration_ticks * 2
					AND user_data.playback_position_ticks::numeric * 100 < runtime.duration_ticks * 90)`,
				userParameter, minimumResumeDurationTicks))
	}
	return conditions, args
}
