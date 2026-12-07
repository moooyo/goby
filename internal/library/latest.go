package library

import (
	"context"
	"fmt"
	"strings"
)

// LatestItem contains a media item or its container and the matching media count.
type LatestItem struct {
	Item       Item
	ChildCount int
}

type LatestPreferences struct{ ExcludedLibraryIDs []string }

// QueryLatest filters accessible media before grouping and paging by newest media.
// Parent scopes always include descendants. A visible same-library container may
// be returned outside that scope to represent matching episodes or audio tracks.
func (s *Store) QueryLatest(ctx context.Context, query Query, group bool, preferences ...LatestPreferences) ([]LatestItem, error) {
	if len(preferences) > 1 || len(preferences) == 1 && len(preferences[0].ExcludedLibraryIDs) > 1024 {
		return nil, ErrInvalidInput
	}
	query.Recursive = true
	if query.IsFolder == nil {
		leafOnly := false
		query.IsFolder = &leafOnly
	}
	query, err := normalizeItemQuery(query)
	if err != nil {
		return nil, err
	}
	tx, access, err := s.beginSubjectRead(ctx, Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	parentLibraryID, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
	if err != nil {
		return nil, err
	}
	cacheStmt := usePoolCachedStatement(s.pool)
	var singleTypeConstraint string
	if parentLibraryID != "" && parentLibraryID != collectionLibraryID {
		// Probe present leaf types via items_library_type_created_idx (O(1)
		// index probes). When no Episode/Audio rows exist in the target library,
		// grouping is a no-op; and when only one requested leaf type is present
		// (e.g., pure Movies libraries), pinning i.type lets PostgreSQL satisfy
		// ORDER BY created_at DESC LIMIT N directly from items_library_type_created_idx.
		wantAll := len(query.IncludeItemTypes) == 0
		wantType := func(kind string) bool {
			if wantAll {
				return true
			}
			for _, t := range query.IncludeItemTypes {
				if t == kind {
					return true
				}
			}
			return false
		}
		if wantAll || wantType("Episode") || wantType("Audio") || len(query.IncludeItemTypes) > 1 {
			var hasMovie, hasEpisode, hasAudio, hasVideo, hasMusicVideo bool
			if err := txQueryRowCached(ctx, tx, cacheStmt,
				`SELECT
					EXISTS(SELECT 1 FROM items WHERE library_id=$1 AND type='Movie' LIMIT 1),
					EXISTS(SELECT 1 FROM items WHERE library_id=$1 AND type='Episode' LIMIT 1),
					EXISTS(SELECT 1 FROM items WHERE library_id=$1 AND type='Audio' LIMIT 1),
					EXISTS(SELECT 1 FROM items WHERE library_id=$1 AND type='Video' LIMIT 1),
					EXISTS(SELECT 1 FROM items WHERE library_id=$1 AND type='MusicVideo' LIMIT 1)`,
				parentLibraryID).Scan(&hasMovie, &hasEpisode, &hasAudio, &hasVideo, &hasMusicVideo); err != nil {
				return nil, fmt.Errorf("check latest library leaf types: %w", err)
			}
			if group && (!hasEpisode || !wantType("Episode")) && (!hasAudio || !wantType("Audio")) {
				group = false
			}
			if !group && !wantAll {
				present := make([]string, 0, len(query.IncludeItemTypes))
				knownOnly := true
				for _, t := range query.IncludeItemTypes {
					switch t {
					case "Movie":
						if hasMovie {
							present = append(present, t)
						}
					case "Episode":
						if hasEpisode {
							present = append(present, t)
						}
					case "Audio":
						if hasAudio {
							present = append(present, t)
						}
					case "Video":
						if hasVideo {
							present = append(present, t)
						}
					case "MusicVideo":
						if hasMusicVideo {
							present = append(present, t)
						}
					default:
						knownOnly = false
					}
				}
				if knownOnly && len(present) == 1 {
					singleTypeConstraint = present[0]
					query.IncludeItemTypes = nil
				}
			}
		}
	} else if group && len(query.IncludeItemTypes) > 0 {
		hasGroupable := false
		for _, t := range query.IncludeItemTypes {
			if t == "Episode" || t == "Audio" {
				hasGroupable = true
				break
			}
		}
		if !hasGroupable {
			group = false
		}
	}
	prefix, filter, args := itemQuerySQL(query, access, parentLibraryID)
	if singleTypeConstraint != "" {
		filter += " AND i.type = " + policySQLString(singleTypeConstraint)
	}
	if len(preferences) == 1 && len(preferences[0].ExcludedLibraryIDs) > 0 {
		args = append(args, preferences[0].ExcludedLibraryIDs)
		filter += fmt.Sprintf(" AND NOT i.library_id=ANY($%d::text[])", len(args))
	}
	filter += " AND NOT i.is_folder AND i.type <> 'CollectionFolder'"
	args = append(args, query.Limit, query.StartIndex)
	pagination := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	statement := prefix + "SELECT " + access.itemColumnsSQL() + ", 1 FROM items i WHERE " + filter +
		" ORDER BY i.created_at DESC, i.id ASC" + pagination
	if group {
		statement = latestGroupedSQL(prefix, filter, pagination, access)
	} else {
		selected := `latest_page AS MATERIALIZED (
			SELECT id, row_number() OVER () AS page_ord FROM (
				SELECT i.id FROM items i WHERE ` + filter + ` ORDER BY i.created_at DESC, i.id ASC` + pagination + `
			) ordered_latest
		)`
		statement = appendItemQueryCTE(prefix, selected) + "SELECT " + access.itemColumnsSQL() + ", 1" +
			" FROM latest_page page JOIN items i ON i.id = page.id ORDER BY page.page_ord"
	}
	cacheLatest := cacheStmt && access.hasShareablePolicySQL() && queryHasCacheableShape(query) &&
		(len(preferences) == 0 || len(preferences[0].ExcludedLibraryIDs) == 0)
	statement = projectBrowseColumnsSQL(statement, query.Projection, queryCanIncludeMusicEntities(query))
	rows, err := txQueryCached(ctx, tx, cacheLatest, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query latest library items: %w", err)
	}
	defer rows.Close()
	items := make([]LatestItem, 0)
	for rows.Next() {
		var latest LatestItem
		latest.Item, err = scanItem(rows, &latest.ChildCount)
		if err != nil {
			return nil, fmt.Errorf("scan latest library item: %w", err)
		}
		latest.Item.CanPlay = access.canPlay
		items = append(items, latest)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read latest library items: %w", err)
	}
	rows.Close()
	selectedItems := make([]Item, len(items))
	for index := range items {
		selectedItems[index] = items[index].Item
	}
	if !query.Projection.UserDataDisabled {
		if err := attachUserDataCached(ctx, tx, cacheStmt, query.UserID, selectedItems, access); err != nil {
			return nil, err
		}
	}
	if !query.Projection.SubtitlesDisabled {
		if err := attachCatalogSubtitles(ctx, tx, cacheStmt, selectedItems); err != nil {
			return nil, err
		}
	}
	for index := range items {
		items[index].Item = selectedItems[index]
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("complete latest library query: %w", err)
	}
	return items, nil
}

func latestGroupedSQL(prefix, filter, pagination string, scopes ...libraryAccess) string {
	access := unrestrictedLibraryAccess()
	if len(scopes) != 0 {
		access = scopes[0]
	}
	if prefix == "" {
		prefix = "WITH RECURSIVE "
	} else {
		prefix = strings.TrimSpace(prefix) + ", "
	}
	latestLibraryFilter := `($1::boolean OR i.library_id = ANY($2::text[])) AND `
	if access.all {
		latestLibraryFilter = ""
	}
	// Deduplicate distinct parent folders before walking ancestors so episodes in
	// the same season and tracks in the same album share one parent traversal.
	// The ancestor walk never leaves a source's library, stops at the first
	// matching container, and rejects repeated IDs in a corrupt parent cycle.
	return prefix + `source_items AS (
		SELECT i.id, i.library_id, i.parent_id, i.type, i.created_at
		FROM items i WHERE ` + filter + `
	), parent_candidates AS (
		SELECT DISTINCT source.parent_id, source.library_id,
			CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END AS target_type
		FROM source_items source
		WHERE source.type IN ('Episode', 'Audio') AND source.parent_id IS NOT NULL AND source.parent_id <> source.id
	), ancestors AS (
		SELECT candidate.parent_id AS start_parent_id, candidate.library_id, candidate.target_type,
			parent.id, parent.parent_id, parent.type, ARRAY[parent.id] AS visited
		FROM parent_candidates candidate
		JOIN items parent ON parent.id = candidate.parent_id AND parent.library_id = candidate.library_id
		WHERE ` + access.ordinarySQL("parent") + `
		UNION ALL
		SELECT ancestor.start_parent_id, ancestor.library_id, ancestor.target_type,
			parent.id, parent.parent_id, parent.type, ancestor.visited || parent.id
		FROM ancestors ancestor
		JOIN items parent ON parent.id = ancestor.parent_id AND parent.library_id = ancestor.library_id
		WHERE ancestor.type <> ancestor.target_type AND NOT parent.id = ANY(ancestor.visited) AND ` + access.ordinarySQL("parent") + `
	), parent_targets AS (
		SELECT start_parent_id, library_id, target_type, id AS container_id
		FROM ancestors
		WHERE type = target_type
	), latest_groups AS (
		SELECT COALESCE(target.container_id, source.id) AS group_id, source.library_id,
			count(*) AS child_count, max(source.created_at) AS newest_created_at
		FROM source_items source
		LEFT JOIN parent_targets target
			ON source.type IN ('Episode', 'Audio')
			AND source.parent_id IS DISTINCT FROM source.id
			AND target.start_parent_id = source.parent_id
			AND target.library_id = source.library_id
			AND target.target_type = CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END
		GROUP BY COALESCE(target.container_id, source.id), source.library_id
	), latest_page AS MATERIALIZED (
		SELECT group_id, library_id, child_count, row_number() OVER () AS page_ord FROM (
			SELECT latest.group_id, latest.library_id, latest.child_count
			FROM latest_groups latest
			JOIN items i ON i.id = latest.group_id AND i.library_id = latest.library_id
			WHERE ` + latestLibraryFilter + access.ordinarySQL("i") + `
			ORDER BY latest.newest_created_at DESC, i.id ASC` + pagination + `
		) ordered_latest
	)
	SELECT ` + access.itemColumnsSQL() + `, page.child_count
	FROM latest_page page
	JOIN items i ON i.id = page.group_id AND i.library_id = page.library_id
	ORDER BY page.page_ord`
}
