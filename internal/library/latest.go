package library

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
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
	cacheLatest := cacheStmt && access.hasShareablePolicySQL() && queryHasCacheableShape(query) &&
		(len(preferences) == 0 || len(preferences[0].ExcludedLibraryIDs) == 0)
	if group && latestGroupedFastPathEligible(query) {
		items, handled, err := s.tryLatestGroupedFastPath(ctx, tx, cacheLatest, prefix, filter, args, query, access)
		if err != nil {
			return nil, fmt.Errorf("query latest library items: %w", err)
		}
		if handled {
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
	}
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

func latestGroupedFastPathEligible(query Query) bool {
	if query.Limit <= 0 || query.StartIndex+query.Limit > 128 {
		return false
	}
	for _, t := range query.IncludeItemTypes {
		switch t {
		case "Movie", "Video", "MusicVideo", "Episode", "Audio":
		default:
			return false
		}
	}
	return true
}

func (s *Store) tryLatestGroupedFastPath(ctx context.Context, tx pgx.Tx, cacheStmt bool, prefix, filter string, baseArgs []any, query Query, access libraryAccess) ([]LatestItem, bool, error) {
	k := query.StartIndex + query.Limit
	p := max(k*64, 512)
	args := make([]any, 0, len(baseArgs)+4)
	args = append(args, baseArgs...)
	args = append(args, query.Limit, query.StartIndex, k, p)
	limitParam, offsetParam, kParam, pParam := len(args)-3, len(args)-2, len(args)-1, len(args)

	ctePrefix := prefix
	if ctePrefix == "" {
		ctePrefix = "WITH RECURSIVE "
	} else {
		ctePrefix = strings.TrimSpace(ctePrefix) + ", "
	}
	latestLibraryFilter := `($1::boolean OR i.library_id = ANY($2::text[])) AND `
	if access.all {
		latestLibraryFilter = ""
	}

	// Step 1: Resolve exact top-K winning groups via bounded index-ordered prefixes
	// on items_type_created_idx / items_library_type_created_idx. If the watermark
	// proves >= K distinct groups strictly newer than any unseen Episode/Audio row,
	// compute exact child_count only for the <= Limit winning containers.
	fastSQL := ctePrefix + fmt.Sprintf(`ungrouped_raw AS MATERIALIZED (
		SELECT id, library_id, created_at FROM (
			(SELECT i.id, i.library_id, i.created_at FROM items i WHERE i.type = 'Movie' AND %s ORDER BY i.created_at DESC, i.id ASC LIMIT $%d)
			UNION ALL
			(SELECT i.id, i.library_id, i.created_at FROM items i WHERE i.type = 'Video' AND %s ORDER BY i.created_at DESC, i.id ASC LIMIT $%d)
			UNION ALL
			(SELECT i.id, i.library_id, i.created_at FROM items i WHERE i.type = 'MusicVideo' AND %s ORDER BY i.created_at DESC, i.id ASC LIMIT $%d)
		) u
		ORDER BY created_at DESC, id ASC
		LIMIT $%d
	), ungrouped_bound AS MATERIALIZED (
		SELECT CASE WHEN count(*) >= $%d THEN min(created_at) ELSE '-infinity'::timestamptz END AS min_ts
		FROM ungrouped_raw
	), ep_prefix AS MATERIALIZED (
		SELECT ep.id, ep.library_id, ep.parent_id, ep.type, ep.created_at
		FROM ungrouped_bound ub
		CROSS JOIN LATERAL (
			SELECT i.id, i.library_id, i.parent_id, i.type, i.created_at
			FROM items i
			WHERE i.type = 'Episode' AND %s AND i.created_at >= ub.min_ts
			ORDER BY i.created_at DESC, i.id ASC
			LIMIT $%d
		) ep
	), audio_prefix AS MATERIALIZED (
		SELECT au.id, au.library_id, au.parent_id, au.type, au.created_at
		FROM ungrouped_bound ub
		CROSS JOIN LATERAL (
			SELECT i.id, i.library_id, i.parent_id, i.type, i.created_at
			FROM items i
			WHERE i.type = 'Audio' AND %s AND i.created_at >= ub.min_ts
			ORDER BY i.created_at DESC, i.id ASC
			LIMIT $%d
		) au
	), grouped_source AS MATERIALIZED (
		SELECT id, library_id, parent_id, type, created_at FROM ep_prefix
		UNION ALL
		SELECT id, library_id, parent_id, type, created_at FROM audio_prefix
	), cutoffs AS MATERIALIZED (
		SELECT GREATEST(
			CASE WHEN (SELECT count(*) FROM ep_prefix) >= $%d THEN (SELECT min(created_at) FROM ep_prefix) ELSE '-infinity'::timestamptz END,
			CASE WHEN (SELECT count(*) FROM audio_prefix) >= $%d THEN (SELECT min(created_at) FROM audio_prefix) ELSE '-infinity'::timestamptz END
		) AS safe_cutoff
	), parent_candidates AS (
		SELECT DISTINCT source.parent_id, source.library_id,
			CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END AS target_type
		FROM grouped_source source
		WHERE source.parent_id IS NOT NULL AND source.parent_id <> source.id
	), ancestors AS (
		SELECT candidate.parent_id AS start_parent_id, candidate.library_id, candidate.target_type,
			parent.id, parent.parent_id, parent.type, ARRAY[parent.id] AS visited
		FROM parent_candidates candidate
		JOIN items parent ON parent.id = candidate.parent_id AND parent.library_id = candidate.library_id
		WHERE %s
		UNION ALL
		SELECT ancestor.start_parent_id, ancestor.library_id, ancestor.target_type,
			parent.id, parent.parent_id, parent.type, ancestor.visited || parent.id
		FROM ancestors ancestor
		JOIN items parent ON parent.id = ancestor.parent_id AND parent.library_id = ancestor.library_id
		WHERE ancestor.type <> ancestor.target_type AND NOT parent.id = ANY(ancestor.visited) AND %s
	), parent_targets AS (
		SELECT start_parent_id, library_id, target_type, id AS container_id
		FROM ancestors
		WHERE type = target_type
	), grouped_candidates AS (
		SELECT COALESCE(target.container_id, source.id) AS group_id, source.library_id,
			(target.container_id IS NOT NULL) AS is_container,
			CASE WHEN target.container_id IS NOT NULL THEN CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END ELSE '' END AS container_type,
			max(source.created_at) AS newest_created_at
		FROM grouped_source source
		LEFT JOIN parent_targets target
			ON source.parent_id IS DISTINCT FROM source.id
			AND target.start_parent_id = source.parent_id
			AND target.library_id = source.library_id
			AND target.target_type = CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END
		GROUP BY COALESCE(target.container_id, source.id), source.library_id,
			(target.container_id IS NOT NULL),
			CASE WHEN target.container_id IS NOT NULL THEN CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END ELSE '' END
	), all_candidates AS MATERIALIZED (
		SELECT c.group_id, c.library_id, c.is_container, c.container_type, c.newest_created_at
		FROM (
			SELECT id AS group_id, library_id, false AS is_container, ''::text AS container_type, created_at AS newest_created_at
			FROM ungrouped_raw
			UNION ALL
			SELECT group_id, library_id, is_container, container_type, newest_created_at
			FROM grouped_candidates
		) c
		JOIN items i ON i.id = c.group_id AND i.library_id = c.library_id
		WHERE %s%s
	), completeness AS MATERIALIZED (
		SELECT (
			c.safe_cutoff = '-infinity'::timestamptz
			OR (SELECT count(*) FROM all_candidates WHERE newest_created_at > c.safe_cutoff) >= $%d
		) AS ok
		FROM cutoffs c
	), winning_page AS MATERIALIZED (
		SELECT group_id, library_id, is_container, container_type, row_number() OVER () AS page_ord
		FROM (
			SELECT a.group_id, a.library_id, a.is_container, a.container_type
			FROM all_candidates a, completeness comp
			WHERE comp.ok
			ORDER BY a.newest_created_at DESC, a.group_id ASC
			LIMIT $%d OFFSET $%d
		) p
	), win_descendants AS (
		SELECT w.group_id AS root_id, w.library_id, w.container_type, w.group_id AS item_id,
			true AS is_folder, w.container_type AS item_type, ARRAY[w.group_id] AS visited
		FROM winning_page w
		WHERE w.is_container
		UNION ALL
		SELECT d.root_id, d.library_id, d.container_type, child.id,
			child.is_folder, child.type, d.visited || child.id
		FROM win_descendants d
		JOIN items child ON child.parent_id = d.item_id AND child.library_id = d.library_id
		WHERE d.is_folder
			AND NOT child.id = ANY(d.visited)
			AND child.type <> d.container_type
			AND %s
	), win_counts AS MATERIALIZED (
		SELECT d.root_id AS group_id, count(*) AS child_count
		FROM win_descendants d
		JOIN items i ON i.id = d.item_id AND i.library_id = d.library_id
		WHERE NOT d.is_folder
			AND d.item_type = CASE WHEN d.container_type = 'Series' THEN 'Episode' ELSE 'Audio' END
			AND %s
		GROUP BY d.root_id
	)
	SELECT comp.ok, page.group_id, COALESCE(wc.child_count, 1)::integer
	FROM completeness comp
	LEFT JOIN winning_page page ON true
	LEFT JOIN win_counts wc ON wc.group_id = page.group_id
	ORDER BY page.page_ord`,
		filter, kParam,
		filter, kParam,
		filter, kParam,
		kParam, kParam,
		filter, pParam,
		filter, pParam,
		pParam, pParam,
		access.ordinarySQL("parent"), access.ordinarySQL("parent"),
		latestLibraryFilter, access.ordinarySQL("i"),
		kParam, limitParam, offsetParam,
		access.ordinarySQL("child"),
		filter,
	)

	rows, err := txQueryCached(ctx, tx, cacheStmt, fastSQL, args...)
	if err != nil {
		return nil, false, err
	}
	var ids []string
	var counts []int
	complete := false
	for rows.Next() {
		var ok bool
		var id *string
		var count int
		if err := rows.Scan(&ok, &id, &count); err != nil {
			rows.Close()
			return nil, false, err
		}
		complete = ok
		if ok && id != nil {
			ids = append(ids, *id)
			counts = append(counts, count)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, err
	}
	rows.Close()
	if !complete {
		return nil, false, nil
	}
	if len(ids) == 0 {
		return []LatestItem{}, true, nil
	}

	projSQL := projectBrowseColumnsSQL(
		`SELECT `+access.itemColumnsSQL()+`, page.child_count
		FROM unnest($1::text[], $2::integer[]) WITH ORDINALITY AS page(id, child_count, ordinal)
		JOIN items i ON i.id = page.id
		ORDER BY page.ordinal`,
		query.Projection, queryCanIncludeMusicEntities(query),
	)
	itemRows, err := txQueryCached(ctx, tx, cacheStmt, projSQL, ids, counts)
	if err != nil {
		return nil, false, err
	}
	defer itemRows.Close()
	items := make([]LatestItem, 0, len(ids))
	for itemRows.Next() {
		var latest LatestItem
		latest.Item, err = scanItem(itemRows, &latest.ChildCount)
		if err != nil {
			return nil, false, err
		}
		latest.Item.CanPlay = access.canPlay
		items = append(items, latest)
	}
	if err := itemRows.Err(); err != nil {
		return nil, false, err
	}
	return items, true, nil
}
