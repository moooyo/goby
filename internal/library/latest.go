package library

import (
	"context"
	"errors"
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
	if items, handled, err := s.tryQueryLatestSingleQuery(ctx, query, group, preferences); handled {
		return items, err
	}
	tx, access, err := s.beginSubjectRead(ctx, Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	cacheStmt := usePoolCachedStatement(s.pool)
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
	needLeafProbe := query.ParentID != "" && (wantAll || wantType("Episode") || wantType("Audio") || len(query.IncludeItemTypes) > 1)
	var parentLibraryID string
	var hasMovie, hasEpisode, hasAudio, hasVideo, hasMusicVideo bool
	if needLeafProbe {
		var err error
		parentLibraryID, hasMovie, hasEpisode, hasAudio, hasVideo, hasMusicVideo, err = readOrdinaryQueryParentWithLatestLeafTypes(ctx, tx, cacheStmt, query.ParentID, access)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		parentLibraryID, err = readOrdinaryQueryParent(ctx, tx, query.ParentID, access)
		if err != nil {
			return nil, err
		}
	}
	var singleTypeConstraint string
	if parentLibraryID != "" && parentLibraryID != collectionLibraryID {
		// Probe present leaf types via items_library_type_created_idx (O(1)
		// index probes). When no Episode/Audio rows exist in the target library,
		// grouping is a no-op; and when only one requested leaf type is present
		// (e.g., pure Movies libraries), pinning i.type lets PostgreSQL satisfy
		// ORDER BY created_at DESC LIMIT N directly from items_library_type_created_idx.
		if needLeafProbe {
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
		fastPrefix, fastFilter, fastArgs := prefix, filter, args
		excludePlayed := query.IsPlayed != nil && !*query.IsPlayed && query.UserID != ""
		if excludePlayed {
			noPlayedQuery := query
			noPlayedQuery.IsPlayed = nil
			fastPrefix, fastFilter, fastArgs = itemQuerySQL(noPlayedQuery, access, parentLibraryID)
			if singleTypeConstraint != "" {
				fastFilter += " AND i.type = " + policySQLString(singleTypeConstraint)
			}
			if len(preferences) == 1 && len(preferences[0].ExcludedLibraryIDs) > 0 {
				fastArgs = append(fastArgs, preferences[0].ExcludedLibraryIDs)
				fastFilter += fmt.Sprintf(" AND NOT i.library_id=ANY($%d::text[])", len(fastArgs))
			}
			fastFilter += " AND NOT i.is_folder AND i.type <> 'CollectionFolder'"
		}
		items, handled, err := s.tryLatestGroupedFastPath(ctx, tx, cacheLatest, fastPrefix, fastFilter, fastArgs, query, access, excludePlayed)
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
	var effectiveColumns string
	var mayIncludeMusic bool
	if group {
		effectiveColumns = access.itemColumnsSQL()
		mayIncludeMusic = queryCanIncludeMusicEntities(query)
	} else if singleTypeConstraint != "" {
		effectiveColumns = access.scopeSQL(itemColumnsForTypes([]string{singleTypeConstraint}))
		mayIncludeMusic = singleTypeConstraint == "Audio"
	} else {
		effectiveColumns = access.scopeSQL(itemColumnsForTypes(query.IncludeItemTypes))
		mayIncludeMusic = queryCanIncludeMusicEntities(query)
	}
	args = append(args, query.Limit, query.StartIndex)
	pagination := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	statement := prefix + "SELECT " + effectiveColumns + ", 1 FROM items i WHERE " + filter +
		" ORDER BY i.created_at DESC, i.id ASC" + pagination
	if group {
		statement = latestGroupedSQL(prefix, filter, pagination, access)
	} else {
		selected := `latest_page AS MATERIALIZED (
			SELECT id, row_number() OVER () AS page_ord FROM (
				SELECT i.id FROM items i WHERE ` + filter + ` ORDER BY i.created_at DESC, i.id ASC` + pagination + `
			) ordered_latest
		)`
		statement = appendItemQueryCTE(prefix, selected) + "SELECT " + effectiveColumns + ", 1" +
			" FROM latest_page page JOIN items i ON i.id = page.id ORDER BY page.page_ord"
	}
	statement = projectBrowseColumnsSQL(statement, query.Projection, mayIncludeMusic)
	rows, err := txQueryCached(ctx, tx, cacheLatest, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query latest library items: %w", err)
	}
	defer rows.Close()
	items := make([]LatestItem, 0)
	for rows.Next() {
		var latest LatestItem
		latest.Item, err = s.scanItem(rows, &latest.ChildCount)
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

func (s *Store) tryLatestGroupedFastPath(ctx context.Context, tx pgx.Tx, cacheStmt bool, prefix, filter string, baseArgs []any, query Query, access libraryAccess, excludePlayed bool) ([]LatestItem, bool, error) {
	k := query.StartIndex + query.Limit
	p := max(k*64, 512)
	args := make([]any, 0, len(baseArgs)+5)
	args = append(args, baseArgs...)
	args = append(args, query.Limit, query.StartIndex, k, p)
	limitParam, offsetParam, kParam, pParam := len(args)-3, len(args)-2, len(args)-1, len(args)

	ctePrefix := prefix
	if ctePrefix == "" {
		ctePrefix = "WITH RECURSIVE "
	} else {
		ctePrefix = strings.TrimSpace(ctePrefix) + ", "
	}
	if excludePlayed {
		// Materialize the user's played item IDs once into a single array so every
		// index-ordered prefix scan and winning-container leaf check uses an O(1)
		// hashed ScalarArrayOpExpr InitPlan instead of nested-loop anti-joins or
		// thousands of per-episode user_item_data_pkey probes.
		args = append(args, query.UserID)
		userParam := len(args)
		ctePrefix += fmt.Sprintf(`source_played AS MATERIALIZED (
		SELECT COALESCE(array_agg(item_id), '{}'::text[]) AS ids
		FROM user_item_data
		WHERE user_id = $%d::text AND played
	), `, userParam)
		filter += ` AND NOT (i.id = ANY(COALESCE((SELECT ids FROM source_played), '{}'::text[])))`
	}
	latestLibraryFilter := `($1::boolean OR i.library_id = ANY($2::text[])) AND `
	if access.all {
		latestLibraryFilter = ""
	}

	// Step 1: Resolve exact top-K winning groups via bounded index-ordered prefixes
	// on items_type_created_idx / items_library_type_created_idx. Unroll the common
	// 2-hop parent/descendant walks without recursive ARRAY allocations and evaluate
	// child_count directly during descendant traversal (no items re-join).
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
	), parent_candidates AS MATERIALIZED (
		SELECT DISTINCT source.parent_id, source.library_id,
			CASE WHEN source.type = 'Episode' THEN 'Series' ELSE 'MusicAlbum' END AS target_type
		FROM grouped_source source
		WHERE source.parent_id IS NOT NULL AND source.parent_id <> source.id
	), p_hop1 AS MATERIALIZED (
		SELECT c.parent_id AS start_parent_id, c.library_id, c.target_type,
			p1.id, p1.parent_id, p1.type
		FROM parent_candidates c
		JOIN items p1 ON p1.id = c.parent_id AND p1.library_id = c.library_id
		WHERE %s
	), p_hop2 AS MATERIALIZED (
		SELECT h1.start_parent_id, h1.library_id, h1.target_type,
			h1.id AS prev_id, p2.id, p2.parent_id, p2.type
		FROM p_hop1 h1
		JOIN items p2 ON p2.id = h1.parent_id AND p2.library_id = h1.library_id
		WHERE h1.type <> h1.target_type AND p2.id <> h1.id AND %s
	), deep_ancestors AS (
		SELECT h2.start_parent_id, h2.library_id, h2.target_type,
			p3.id, p3.parent_id, p3.type, ARRAY[h2.prev_id, h2.id, p3.id] AS visited
		FROM p_hop2 h2
		JOIN items p3 ON p3.id = h2.parent_id AND p3.library_id = h2.library_id
		WHERE h2.type <> h2.target_type AND p3.id <> h2.prev_id AND p3.id <> h2.id AND %s
		UNION ALL
		SELECT a.start_parent_id, a.library_id, a.target_type,
			p.id, p.parent_id, p.type, a.visited || p.id
		FROM deep_ancestors a
		JOIN items p ON p.id = a.parent_id AND p.library_id = a.library_id
		WHERE a.type <> a.target_type AND NOT p.id = ANY(a.visited) AND %s
	), parent_targets AS (
		SELECT start_parent_id, library_id, target_type, id AS container_id FROM p_hop1 WHERE type = target_type
		UNION ALL
		SELECT start_parent_id, library_id, target_type, id AS container_id FROM p_hop2 WHERE type = target_type
		UNION ALL
		SELECT start_parent_id, library_id, target_type, id AS container_id FROM deep_ancestors WHERE type = target_type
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
	), win_h1 AS MATERIALIZED (
		SELECT w.group_id AS root_id, w.library_id, w.container_type,
			i.id AS item_id, i.is_folder,
			(NOT i.is_folder AND i.type = CASE WHEN w.container_type = 'Series' THEN 'Episode' ELSE 'Audio' END AND (%s)) AS matched
		FROM winning_page w
		JOIN items i ON i.parent_id = w.group_id AND i.library_id = w.library_id
		WHERE w.is_container AND i.id <> w.group_id AND i.type <> w.container_type AND %s
	), win_h2 AS MATERIALIZED (
		SELECT h1.root_id, h1.library_id, h1.container_type,
			i.id AS item_id, i.is_folder,
			(NOT i.is_folder AND i.type = CASE WHEN h1.container_type = 'Series' THEN 'Episode' ELSE 'Audio' END AND (%s)) AS matched
		FROM win_h1 h1
		JOIN items i ON i.parent_id = h1.item_id AND i.library_id = h1.library_id
		WHERE h1.is_folder AND i.id <> h1.root_id AND i.id <> h1.item_id AND i.type <> h1.container_type AND %s
	), win_deep AS (
		SELECT h2.root_id, h2.library_id, h2.container_type, h2.item_id,
			h2.is_folder, false AS matched, ARRAY[h2.root_id, h2.item_id] AS visited
		FROM win_h2 h2
		WHERE h2.is_folder
		UNION ALL
		SELECT d.root_id, d.library_id, d.container_type, i.id,
			i.is_folder,
			(NOT i.is_folder AND i.type = CASE WHEN d.container_type = 'Series' THEN 'Episode' ELSE 'Audio' END AND (%s)),
			d.visited || i.id
		FROM win_deep d
		JOIN items i ON i.parent_id = d.item_id AND i.library_id = d.library_id
		WHERE d.is_folder AND NOT i.id = ANY(d.visited) AND i.type <> d.container_type AND %s
	), win_counts AS MATERIALIZED (
		SELECT root_id AS group_id, count(*) AS child_count
		FROM (
			SELECT root_id FROM win_h1 WHERE matched
			UNION ALL
			SELECT root_id FROM win_h2 WHERE matched
			UNION ALL
			SELECT root_id FROM win_deep WHERE matched
		) matched_children
		GROUP BY root_id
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
		access.ordinarySQL("p1"), access.ordinarySQL("p2"), access.ordinarySQL("p3"), access.ordinarySQL("p"),
		latestLibraryFilter, access.ordinarySQL("i"),
		kParam, limitParam, offsetParam,
		filter, access.ordinarySQL("i"),
		filter, access.ordinarySQL("i"),
		filter, access.ordinarySQL("i"),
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
		latest.Item, err = s.scanItem(itemRows, &latest.ChildCount)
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

// readOrdinaryQueryParentWithLatestLeafTypes validates the parent scope and
// probes the library's present leaf media types in one statement, saving a
// database round-trip on every library-scoped /Items/Latest call.
func readOrdinaryQueryParentWithLatestLeafTypes(ctx context.Context, tx pgx.Tx, cacheStmt bool, parentID string, access libraryAccess) (string, bool, bool, bool, bool, bool, error) {
	if parentID == "" {
		return "", false, false, false, false, false, nil
	}
	var libraryID string
	var hasMovie, hasEpisode, hasAudio, hasVideo, hasMusicVideo bool
	err := txQueryRowCached(ctx, tx, cacheStmt && access.hasShareablePolicySQL(), `SELECT i.library_id,
		CASE WHEN i.library_id <> `+policySQLString(collectionLibraryID)+` THEN EXISTS(SELECT 1 FROM items l WHERE l.library_id=i.library_id AND l.type='Movie' LIMIT 1) ELSE false END,
		CASE WHEN i.library_id <> `+policySQLString(collectionLibraryID)+` THEN EXISTS(SELECT 1 FROM items l WHERE l.library_id=i.library_id AND l.type='Episode' LIMIT 1) ELSE false END,
		CASE WHEN i.library_id <> `+policySQLString(collectionLibraryID)+` THEN EXISTS(SELECT 1 FROM items l WHERE l.library_id=i.library_id AND l.type='Audio' LIMIT 1) ELSE false END,
		CASE WHEN i.library_id <> `+policySQLString(collectionLibraryID)+` THEN EXISTS(SELECT 1 FROM items l WHERE l.library_id=i.library_id AND l.type='Video' LIMIT 1) ELSE false END,
		CASE WHEN i.library_id <> `+policySQLString(collectionLibraryID)+` THEN EXISTS(SELECT 1 FROM items l WHERE l.library_id=i.library_id AND l.type='MusicVideo' LIMIT 1) ELSE false END
		FROM items i
		WHERE i.id = $1 AND ($2::boolean OR i.library_id = ANY($3::text[]) OR i.library_id = `+policySQLString(collectionLibraryID)+`) AND `+access.ordinarySQL("i"),
		parentID, access.all, access.folders).
		Scan(&libraryID, &hasMovie, &hasEpisode, &hasAudio, &hasVideo, &hasMusicVideo)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, false, false, false, false, ErrNotFound
	}
	if err != nil {
		return "", false, false, false, false, false, fmt.Errorf("read latest query parent: %w", err)
	}
	return libraryID, hasMovie, hasEpisode, hasAudio, hasVideo, hasMusicVideo, nil
}
