package library

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// NextUpQuery contains the catalog filters declared by the pinned TvShowsService
// contract. Projection controls only attachments after candidate selection.
type NextUpQuery struct {
	UserID, SeriesID, ParentID string
	ApplicationCredentialID    string
	StartIndex, Limit          int
	Projection                 QueryProjection
	// CountOnly returns totals without changing the default Limit=0 page behavior.
	CountOnly bool
}

// The general Item representation uses integer zero for absent indexes. Preserve
// SQL NULLs while ordering candidates and normalize only the selected projection.
var nextUpItemColumns = strings.NewReplacer(
	"i.index_number,", "COALESCE(i.index_number, 0),",
	"i.parent_index_number,", "COALESCE(i.parent_index_number, 0),",
).Replace(itemColumns)

const nextUpEmptyHistoryFastPathSQL = `SELECT is_administrator, is_disabled, policy,
	EXISTS(
		SELECT 1 FROM user_item_data
		WHERE user_id = $1 AND (played OR play_count > 0 OR playback_position_ticks > 0 OR last_played_at IS NOT NULL)
		LIMIT 1
	)
	FROM users WHERE id = $1`

// NextUp selects unwatched episodes from authorized series. Permission checks,
// series activity, selection, counts, and the result page share one user
// snapshot; only the requested user's playback history participates.
func (s *Store) NextUp(ctx context.Context, query NextUpQuery) (ItemResult, error) {
	query, err := normalizeNextUpQuery(query)
	if err != nil {
		return ItemResult{}, err
	}
	if s != nil && s.pool != nil && query.ApplicationCredentialID == "" && query.SeriesID == "" && query.ParentID == "" {
		var administrator, disabled, hasHistory bool
		var policyRaw []byte
		err := poolQueryRowCached(ctx, s.pool, nextUpEmptyHistoryFastPathSQL, query.UserID).
			Scan(&administrator, &disabled, &policyRaw, &hasHistory)
		if errors.Is(err, pgx.ErrNoRows) {
			return ItemResult{}, ErrForbidden
		}
		if err != nil {
			return ItemResult{}, fmt.Errorf("check next-up history: %w", err)
		}
		if disabled {
			return ItemResult{}, ErrForbidden
		}
		if _, err := parseLibraryPolicy(policyRaw); err != nil {
			return ItemResult{}, err
		}
		if !hasHistory {
			return ItemResult{Items: make([]Item, 0)}, nil
		}
	}
	tx, access, err := s.beginSubjectRead(ctx, Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID})
	if err != nil {
		return ItemResult{}, err
	}
	defer rollback(tx)
	if query.SeriesID != "" {
		var id string
		err := tx.QueryRow(ctx, `SELECT i.id FROM items i WHERE i.id = $1 AND i.type = 'Series' AND i.is_folder
			AND ($2::boolean OR i.library_id = ANY($3::text[])) AND `+access.ordinarySQL("i"), query.SeriesID, access.all, access.folders).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ItemResult{}, ErrNotFound
		}
		if err != nil {
			return ItemResult{}, fmt.Errorf("authorize next-up series: %w", err)
		}
	}
	if _, err := readOrdinaryQueryParent(ctx, tx, query.ParentID, access); err != nil {
		return ItemResult{}, err
	}
	cacheStmt := usePoolCachedStatement(s.pool)
	unrestrictedPolicy := access.hasShareablePolicySQL()
	globalAllFolders := access.all && query.SeriesID == "" && query.ParentID == ""
	var args []any
	var prefix string
	var limitParam, offsetParam int
	if globalAllFolders {
		var hasCustomDisplayOrder bool
		if err := txQueryRowCached(ctx, tx, cacheStmt,
			`SELECT EXISTS(SELECT 1 FROM series_display_orders WHERE display_order IN ('Dvd','Absolute') LIMIT 1)`).
			Scan(&hasCustomDisplayOrder); err != nil {
			return ItemResult{}, fmt.Errorf("check next-up display orders: %w", err)
		}
		args = []any{query.UserID}
		prefix = nextUpGlobalAllFoldersSQL(access, hasCustomDisplayOrder)
		limitParam, offsetParam = 2, 3
	} else {
		args = []any{query.UserID, access.all, access.folders, query.SeriesID, query.ParentID}
		prefix = nextUpScopeSQLFor(query.SeriesID == "", query.ParentID != "", access) + nextUpCandidateSQL()
		limitParam, offsetParam = 6, 7
	}
	result := ItemResult{Items: make([]Item, 0)}
	if query.CountOnly {
		if err := txQueryRowCached(ctx, tx, cacheStmt && unrestrictedPolicy, prefix+"SELECT count(*) FROM next_up WHERE candidate_rank = 1", args...).Scan(&result.TotalRecordCount); err != nil {
			return ItemResult{}, fmt.Errorf("count next-up episodes: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return ItemResult{}, fmt.Errorf("complete next-up count: %w", err)
		}
		return result, nil
	}
	args = append(args, query.Limit, query.StartIndex)
	// Materialize only the candidate keys and ordering facts. Count and page
	// selection share this evaluation; full item projections remain behind the
	// page boundary in the same repeatable-read authorization snapshot.
	var ids []string
	if err := txQueryRowCached(ctx, tx, cacheStmt && unrestrictedPolicy, prefix+fmt.Sprintf(`, selected_next_up AS MATERIALIZED (
		SELECT id, last_activity, series_sort_name, series_id, episode_order
		FROM next_up WHERE candidate_rank = 1
	) SELECT (SELECT count(*) FROM selected_next_up), ARRAY(
		SELECT id FROM selected_next_up
		ORDER BY last_activity DESC NULLS LAST, lower(series_sort_name), series_id, episode_order, id
		LIMIT $%d OFFSET $%d
	)`, limitParam, offsetParam), args...).Scan(&result.TotalRecordCount, &ids); err != nil {
		return ItemResult{}, fmt.Errorf("select next-up episodes: %w", err)
	}
	if len(ids) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return ItemResult{}, fmt.Errorf("complete empty next-up page: %w", err)
		}
		return result, nil
	}
	rows, err := txQueryCached(ctx, tx, cacheStmt && unrestrictedPolicy, "SELECT "+access.scopeSQL(projectBrowseColumnsSQL(nextUpItemColumns, query.Projection, false))+`
		FROM unnest($1::text[]) WITH ORDINALITY AS page(id, ordinal)
		JOIN items i ON i.id = page.id ORDER BY page.ordinal`, ids)
	if err != nil {
		return ItemResult{}, fmt.Errorf("query next-up episodes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		item, err := s.scanItem(rows)
		if err != nil {
			return ItemResult{}, fmt.Errorf("read next-up episode: %w", err)
		}
		item.CanPlay = access.canPlay
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return ItemResult{}, fmt.Errorf("read next-up result: %w", err)
	}
	rows.Close()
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
	if err := tx.Commit(ctx); err != nil {
		return ItemResult{}, fmt.Errorf("complete next-up query: %w", err)
	}
	return result, nil
}

func normalizeNextUpQuery(query NextUpQuery) (NextUpQuery, error) {
	if strings.TrimSpace(query.UserID) == "" || !validSubject(Subject{UserID: query.UserID, ApplicationCredentialID: query.ApplicationCredentialID}) || query.StartIndex < 0 || query.Limit < 0 || query.Limit > 1000 {
		return NextUpQuery{}, ErrInvalidInput
	}
	for _, value := range []string{query.UserID, query.SeriesID, query.ParentID} {
		if !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return NextUpQuery{}, ErrInvalidInput
		}
	}
	if query.Limit == 0 {
		query.Limit = 100
	}
	return query, nil
}

func nextUpScopeSQL(scopes ...libraryAccess) string {
	access := unrestrictedLibraryAccess()
	if len(scopes) != 0 {
		access = scopes[0]
	}
	return nextUpScopeSQLFor(false, true, access)
}

func nextUpScopeSQLFor(globalOnly, hasParent bool, access libraryAccess) string {
	var b strings.Builder
	b.WriteString("WITH RECURSIVE ")
	if hasParent {
		b.WriteString(`parent_scope AS (
		SELECT i.id, i.library_id FROM items i WHERE i.id = $5::text
			AND ($2::boolean OR i.library_id = ANY($3::text[])) AND ` + access.ordinarySQL("i") + `
		UNION
		SELECT child.id, child.library_id FROM items child JOIN parent_scope parent
			ON child.parent_id = parent.id AND child.library_id = parent.library_id
		WHERE ` + access.ordinarySQL("child") + `
	), `)
	}
	seriesFilter := `AND ($4::text = '' OR series.id = $4)`
	if globalOnly {
		// Global NextUp requires activity.has_history = true, so prune to only the
		// series that contain at least one episode with user playback history
		// before expanding series_tree across the catalog.
		b.WriteString(`history_episodes AS (
		SELECT ep.id, ep.parent_id, ep.library_id
		FROM user_item_data d
		JOIN items ep ON ep.id = d.item_id
		WHERE d.user_id = $1::text
			AND (d.played OR d.play_count > 0 OR d.playback_position_ticks > 0 OR d.last_played_at IS NOT NULL)
			AND ep.type = 'Episode' AND NOT ep.is_folder
			AND ($2::boolean OR ep.library_id = ANY($3::text[]))
			AND ` + access.ordinarySQL("ep") + `
	), active_series_walk AS (
		SELECT ep.parent_id AS id, ep.library_id, ARRAY[ep.id, ep.parent_id] AS visited
		FROM history_episodes ep
		WHERE ep.parent_id IS NOT NULL AND ep.parent_id <> ep.id
		UNION
		SELECT parent.parent_id, parent.library_id, walk.visited || parent.parent_id
		FROM active_series_walk walk
		JOIN items parent ON parent.id = walk.id AND parent.library_id = walk.library_id
		WHERE parent.type <> 'Series' AND parent.parent_id IS NOT NULL
			AND NOT parent.parent_id = ANY(walk.visited) AND ` + access.ordinarySQL("parent") + `
	), active_series AS MATERIALIZED (
		SELECT DISTINCT s.id
		FROM active_series_walk walk
		JOIN items s ON s.id = walk.id AND s.library_id = walk.library_id
		WHERE s.type = 'Series' AND s.is_folder
			AND ($2::boolean OR s.library_id = ANY($3::text[]))
			AND ` + access.ordinarySQL("s") + `
	), `)
		seriesFilter = `AND series.id IN (SELECT id FROM active_series)`
	}
	inScopeExpr := `($5::text = '')`
	if hasParent {
		inScopeExpr = `($5::text = '' OR episode.id IN (SELECT id FROM parent_scope))`
	}
	b.WriteString(`series_tree AS (
		SELECT series.id AS series_id, series.id AS item_id, series.library_id, NULL::integer AS season_number
		FROM items series WHERE series.type = 'Series' AND series.is_folder
			AND ($2::boolean OR series.library_id = ANY($3::text[]))
			` + seriesFilter + ` AND ` + access.ordinarySQL("series") + `
		UNION
		SELECT parent.series_id, child.id, child.library_id,
			CASE WHEN child.type = 'Season' THEN child.index_number ELSE parent.season_number END
		FROM series_tree parent JOIN items child
			ON child.parent_id = parent.item_id AND child.library_id = parent.library_id
		WHERE child.type <> 'Series' AND ` + access.ordinarySQL("child") + `
	), episode_state AS (
		SELECT episode.id, episode.library_id, tree.series_id, series.sort_name AS series_sort_name,
			COALESCE(episode.parent_index_number, tree.season_number) AS season_number,
			episode.index_number AS episode_number, episode.sort_name,
			` + seriesDisplayOrderRankSQL("display_order.display_order", "display_entry.ordinal") + ` AS display_rank,
			COALESCE(data.played, false) AS played,
			(NOT COALESCE(data.played, false) AND COALESCE(data.playback_position_ticks, 0) > 0) AS has_partial,
			(COALESCE(data.played, false) OR COALESCE(data.play_count, 0) > 0
				OR COALESCE(data.playback_position_ticks, 0) > 0 OR data.last_played_at IS NOT NULL) AS has_history,
			CASE WHEN COALESCE(data.played, false) OR COALESCE(data.play_count, 0) > 0
				OR COALESCE(data.playback_position_ticks, 0) > 0 OR data.last_played_at IS NOT NULL
				THEN COALESCE(data.last_played_at, data.updated_at) END AS activity_at,
			` + inScopeExpr + ` AS in_scope
		FROM series_tree tree JOIN items episode ON episode.id = tree.item_id AND episode.library_id = tree.library_id
		JOIN items series ON series.id = tree.series_id AND series.library_id = tree.library_id
		LEFT JOIN series_display_orders display_order ON display_order.series_id=tree.series_id
		LEFT JOIN series_display_order_entries display_entry ON display_entry.series_id=tree.series_id
			AND display_order.display_order IN ('Dvd','Absolute')
			AND display_order.provider_series_id=` + seriesDisplayOrderProviderSQL("series") + `
			AND display_entry.season_number=COALESCE(episode.parent_index_number,tree.season_number)
			AND display_entry.episode_number=episode.index_number
		LEFT JOIN user_item_data data ON data.item_id = episode.id AND data.user_id = $1::text
		WHERE episode.type = 'Episode' AND NOT episode.is_folder AND ` + access.ordinarySQL("episode") + `
	), ordered_episodes AS (
		SELECT episode_state.*, row_number() OVER (PARTITION BY series_id
			ORDER BY ` + seriesDisplayOrderSequenceSQL("display_rank", "season_number", "episode_number", "lower(sort_name)", "id", "ASC") + `) AS episode_order
		FROM episode_state
	), series_activity AS (
		SELECT series_id, bool_or(has_history) AS has_history, max(activity_at) AS last_activity,
			max(episode_order) FILTER (WHERE played) AS last_played_order,
			(array_agg(episode_order ORDER BY activity_at DESC NULLS LAST, episode_order)
				FILTER (WHERE has_partial))[1] AS partial_start_order
		FROM ordered_episodes GROUP BY series_id
	), `)
	return b.String()
}

// Candidate policy is deliberately isolated from ACL and tree traversal.
// Captured series-scoped queries return all unwatched episodes after the watched
// cursor, or start at the partially watched episode when no episode is watched.
// Goby uses the highest watched ordinal, and otherwise the most recently active
// partial episode with episode order as a stable tie-break. Multiple simultaneous
// partial episodes remain a Goby policy, not a verified reference behavior.
// Global selection remains a Goby policy: one unwatched episode after the watched
// cursor per active series, otherwise the most recently active partial cursor.
// Count/date-only history without a partial cursor starts at the first episode.
// Positive global results have not been established by reference captures.
func nextUpCandidateSQL() string {
	return `next_up AS (
		SELECT episode.*, activity.last_activity,
			CASE WHEN $4::text <> '' THEN 1::bigint ELSE row_number() OVER (PARTITION BY episode.series_id
				ORDER BY episode.episode_order) END AS candidate_rank
		FROM ordered_episodes episode JOIN series_activity activity ON activity.series_id = episode.series_id
		WHERE NOT episode.played AND episode.in_scope
			AND (($4::text <> '' AND (
					(activity.last_played_order IS NOT NULL AND episode.episode_order > activity.last_played_order)
					OR (activity.last_played_order IS NULL AND episode.episode_order >= activity.partial_start_order)))
				OR ($4::text = '' AND activity.has_history AND (
					(activity.last_played_order IS NOT NULL AND episode.episode_order > activity.last_played_order)
					OR (activity.last_played_order IS NULL AND episode.episode_order >= COALESCE(activity.partial_start_order,1)))))
	) `
}

// nextUpGlobalAllFoldersSQL emits a monomorphic global NextUp query for
// all-folder subjects with no SeriesId or ParentId parameters, allowing
// PostgreSQL's statement cache to lock onto a generic plan instead of
// re-planning polymorphic ($2::boolean OR ...) predicates on every bind.
func nextUpGlobalAllFoldersSQL(access libraryAccess, hasCustomDisplayOrder bool) string {
	if !hasCustomDisplayOrder {
		return nextUpGlobalStandardOrderSQL(access)
	}
	displayOrderSelect := `,
			display_order.display_order,
			display_order.provider_series_id AS order_provider_series_id,
			` + seriesDisplayOrderProviderSQL("s") + ` AS series_provider_id`
	displayOrderJoin := `
		LEFT JOIN series_display_orders display_order ON display_order.series_id = s.id`
	displayRankExpr := seriesDisplayOrderRankSQL("s.display_order", "display_entry.ordinal")
	displayEntryJoin := `
		LEFT JOIN series_display_order_entries display_entry ON display_entry.series_id = tree.series_id
			AND s.display_order IN ('Dvd','Absolute')
			AND s.order_provider_series_id = s.series_provider_id
			AND display_entry.season_number = COALESCE(tree.parent_index_number, tree.season_number)
			AND display_entry.episode_number = tree.episode_number`
	return `WITH RECURSIVE history_episodes AS MATERIALIZED (
		SELECT ep.id, ep.parent_id, ep.library_id,
			d.played, d.playback_position_ticks, d.play_count, d.last_played_at, d.updated_at
		FROM user_item_data d
		JOIN items ep ON ep.id = d.item_id
		WHERE d.user_id = $1::text
			AND (d.played OR d.play_count > 0 OR d.playback_position_ticks > 0 OR d.last_played_at IS NOT NULL)
			AND ep.type = 'Episode' AND NOT ep.is_folder
			AND ` + access.ordinarySQL("ep") + `
	), hop1 AS MATERIALIZED (
		SELECT ep.id AS ep_id, p1.id AS p1_id, p1.parent_id AS p1_parent_id, p1.library_id, p1.type AS p1_type, p1.is_folder AS p1_folder, p1.sort_name AS p1_sort_name
		FROM history_episodes ep
		JOIN items p1 ON p1.id = ep.parent_id AND p1.library_id = ep.library_id
		WHERE ep.parent_id IS NOT NULL AND ep.parent_id <> ep.id AND ` + access.ordinarySQL("p1") + `
	), hop2 AS MATERIALIZED (
		SELECT h.ep_id, h.p1_id, p2.id AS p2_id, p2.parent_id AS p2_parent_id, p2.library_id, p2.type AS p2_type, p2.is_folder AS p2_folder, p2.sort_name AS p2_sort_name
		FROM hop1 h
		JOIN items p2 ON p2.id = h.p1_parent_id AND p2.library_id = h.library_id
		WHERE h.p1_type <> 'Series' AND h.p1_parent_id IS NOT NULL AND h.p1_parent_id <> h.ep_id AND h.p1_parent_id <> h.p1_id
			AND ` + access.ordinarySQL("p2") + `
	), deep_walk AS (
		SELECT h.p2_parent_id AS id, h.library_id, ARRAY[h.ep_id, h.p1_id, h.p2_id, h.p2_parent_id] AS visited
		FROM hop2 h
		WHERE h.p2_type <> 'Series' AND h.p2_parent_id IS NOT NULL AND NOT h.p2_parent_id = ANY(ARRAY[h.ep_id, h.p1_id, h.p2_id])
		UNION
		SELECT parent.parent_id, parent.library_id, walk.visited || parent.parent_id
		FROM deep_walk walk
		JOIN items parent ON parent.id = walk.id AND parent.library_id = walk.library_id
		WHERE parent.type <> 'Series' AND parent.parent_id IS NOT NULL
			AND NOT parent.parent_id = ANY(walk.visited) AND ` + access.ordinarySQL("parent") + `
	), active_series_ids AS (
		SELECT p1_id AS id FROM hop1 WHERE p1_type = 'Series' AND p1_folder
		UNION
		SELECT p2_id AS id FROM hop2 WHERE p2_type = 'Series' AND p2_folder
		UNION
		SELECT s.id FROM deep_walk w JOIN items s ON s.id = w.id AND s.library_id = w.library_id
		WHERE s.type = 'Series' AND s.is_folder AND ` + access.ordinarySQL("s") + `
	), active_series AS MATERIALIZED (
		SELECT s.id, s.library_id, s.sort_name` + displayOrderSelect + `
		FROM active_series_ids a
		JOIN items s ON s.id = a.id` + displayOrderJoin + `
	), series_tree AS (
		SELECT s.id AS series_id, s.id AS item_id, s.library_id,
			NULL::integer AS season_number,
			'Series'::text AS item_type,
			true AS is_folder,
			0::integer AS episode_number,
			NULL::integer AS parent_index_number,
			''::text AS item_sort_name
		FROM active_series s
		UNION
		SELECT parent.series_id, child.id, child.library_id,
			CASE WHEN child.type = 'Season' THEN child.index_number ELSE parent.season_number END,
			child.type,
			child.is_folder,
			child.index_number,
			child.parent_index_number,
			child.sort_name
		FROM series_tree parent JOIN items child
			ON child.parent_id = parent.item_id AND child.library_id = parent.library_id
		WHERE parent.is_folder AND child.type <> 'Series' AND ` + access.ordinarySQL("child") + `
	), episode_state AS (
		SELECT tree.item_id AS id, tree.library_id, tree.series_id, s.sort_name AS series_sort_name,
			COALESCE(tree.parent_index_number, tree.season_number) AS season_number,
			tree.episode_number, tree.item_sort_name AS sort_name,
			` + displayRankExpr + ` AS display_rank,
			COALESCE(data.played, false) AS played,
			(NOT COALESCE(data.played, false) AND COALESCE(data.playback_position_ticks, 0) > 0) AS has_partial,
			(data.id IS NOT NULL) AS has_history,
			CASE WHEN data.id IS NOT NULL THEN COALESCE(data.last_played_at, data.updated_at) END AS activity_at
		FROM series_tree tree
		JOIN active_series s ON s.id = tree.series_id` + displayEntryJoin + `
		LEFT JOIN history_episodes data ON data.id = tree.item_id
		WHERE tree.item_type = 'Episode' AND NOT tree.is_folder
	), ordered_episodes AS (
		SELECT episode_state.*, row_number() OVER (PARTITION BY series_id
			ORDER BY ` + seriesDisplayOrderSequenceSQL("display_rank", "season_number", "episode_number", "lower(sort_name)", "id", "ASC") + `) AS episode_order
		FROM episode_state
	), series_activity AS (
		SELECT series_id, bool_or(has_history) AS has_history, max(activity_at) AS last_activity,
			max(episode_order) FILTER (WHERE played) AS last_played_order,
			(array_agg(episode_order ORDER BY activity_at DESC NULLS LAST, episode_order)
				FILTER (WHERE has_partial))[1] AS partial_start_order
		FROM ordered_episodes GROUP BY series_id
	), next_up AS (
		SELECT episode.*, activity.last_activity,
			row_number() OVER (PARTITION BY episode.series_id ORDER BY episode.episode_order) AS candidate_rank
		FROM ordered_episodes episode JOIN series_activity activity ON activity.series_id = episode.series_id
		WHERE NOT episode.played AND activity.has_history AND (
			(activity.last_played_order IS NOT NULL AND episode.episode_order > activity.last_played_order)
			OR (activity.last_played_order IS NULL AND episode.episode_order >= COALESCE(activity.partial_start_order, 1)))
	) `
}

// nextUpCursorCompareSQL builds a strict (strict=true, ">") or non-strict (">=")
// tuple comparison matching seriesDisplayOrderSequenceSQL(..., "ASC"):
// (season ASC NULLS LAST, episode ASC NULLS LAST, lower(sort_name) ASC NULLS LAST, id ASC).
func nextUpCursorCompareSQL(sCol, eCol, kCol, idCol, csCol, ceCol, ckCol, cidCol string, strict bool) string {
	idOp := ">="
	if strict {
		idOp = ">"
	}
	return fmt.Sprintf(`(
		(%[1]s IS NULL AND %[5]s IS NOT NULL)
		OR (%[1]s IS NOT NULL AND %[5]s IS NOT NULL AND %[1]s > %[5]s)
		OR (%[1]s IS NOT DISTINCT FROM %[5]s AND (
			(%[2]s IS NULL AND %[6]s IS NOT NULL)
			OR (%[2]s IS NOT NULL AND %[6]s IS NOT NULL AND %[2]s > %[6]s)
			OR (%[2]s IS NOT DISTINCT FROM %[6]s AND (
				(%[3]s IS NULL AND %[7]s IS NOT NULL)
				OR (%[3]s IS NOT NULL AND %[7]s IS NOT NULL AND %[3]s > %[7]s)
				OR (%[3]s IS NOT DISTINCT FROM %[7]s AND %[4]s %[9]s %[8]s)
			))
		))
	)`, sCol, eCol, kCol, idCol, csCol, ceCol, ckCol, cidCol, idOp)
}

// nextUpGlobalStandardOrderSQL executes global all-folder NextUp when no custom
// DVD/Absolute display order exists. It computes each active series' last-played
// and partial-playback cursors directly on the small history_episodes set,
// unrolls the standard 2-hop Series -> Season -> Episode tree without UNION
// deduplication, filters out already-passed episodes at scan time, and picks the
// single next episode per series via DISTINCT ON instead of two full WindowAgg
// sorts and array_agg over all episodes of every active series.
func nextUpGlobalStandardOrderSQL(access libraryAccess) string {
	epSeasonExpr := `COALESCE(c2.parent_index_number, CASE WHEN c2.type = 'Season' THEN c2.index_number ELSE l1.season_number END)`
	l1SeasonExpr := `c1.parent_index_number`
	deepSeasonExpr := `COALESCE(dt.parent_index_number, dt.season_number)`
	afterCursor := func(seasonExpr, epNumExpr, sortExpr, idExpr string) string {
		gtLP := nextUpCursorCompareSQL(seasonExpr, epNumExpr, sortExpr, idExpr,
			"sc.lp_season", "sc.lp_episode", "sc.lp_sort_key", "sc.lp_id", true)
		gePC := nextUpCursorCompareSQL(seasonExpr, epNumExpr, sortExpr, idExpr,
			"sc.pc_season", "sc.pc_episode", "sc.pc_sort_key", "sc.pc_id", false)
		return fmt.Sprintf(`(
			(sc.has_lp AND %s)
			OR (NOT sc.has_lp AND (NOT sc.has_pc OR %s))
		)`, gtLP, gePC)
	}
	return `WITH RECURSIVE history_episodes AS MATERIALIZED (
		SELECT ep.id, ep.parent_id, ep.library_id,
			ep.index_number AS episode_number, ep.parent_index_number, ep.sort_name,
			d.played, d.playback_position_ticks,
			COALESCE(d.last_played_at, d.updated_at) AS activity_at
		FROM user_item_data d
		JOIN items ep ON ep.id = d.item_id
		WHERE d.user_id = $1::text
			AND (d.played OR d.play_count > 0 OR d.playback_position_ticks > 0 OR d.last_played_at IS NOT NULL)
			AND ep.type = 'Episode' AND NOT ep.is_folder
			AND ` + access.ordinarySQL("ep") + `
	), hop1 AS MATERIALIZED (
		SELECT ep.id AS ep_id, ep.episode_number, ep.parent_index_number, ep.sort_name,
			ep.played, ep.playback_position_ticks, ep.activity_at,
			p1.id AS p1_id, p1.parent_id AS p1_parent_id, p1.library_id,
			p1.type AS p1_type, p1.sort_name AS p1_sort_name,
			CASE WHEN p1.type = 'Season' THEN p1.index_number ELSE NULL::integer END AS seen_season
		FROM history_episodes ep
		JOIN items p1 ON p1.id = ep.parent_id AND p1.library_id = ep.library_id
		WHERE ep.parent_id IS NOT NULL AND ep.parent_id <> ep.id
			AND p1.is_folder AND ` + access.ordinarySQL("p1") + `
	), hop2 AS MATERIALIZED (
		SELECT h.ep_id, h.episode_number, h.parent_index_number, h.sort_name,
			h.played, h.playback_position_ticks, h.activity_at, h.p1_id,
			p2.id AS p2_id, p2.parent_id AS p2_parent_id, p2.library_id,
			p2.type AS p2_type, p2.sort_name AS p2_sort_name,
			COALESCE(h.seen_season, CASE WHEN p2.type = 'Season' THEN p2.index_number ELSE NULL::integer END) AS seen_season
		FROM hop1 h
		JOIN items p2 ON p2.id = h.p1_parent_id AND p2.library_id = h.library_id
		WHERE h.p1_type <> 'Series' AND h.p1_parent_id IS NOT NULL
			AND h.p1_parent_id <> h.ep_id AND h.p1_parent_id <> h.p1_id
			AND p2.is_folder AND ` + access.ordinarySQL("p2") + `
	), deep_walk AS (
		SELECT h.ep_id, h.p2_parent_id AS id, h.library_id, h.seen_season,
			ARRAY[h.ep_id, h.p1_id, h.p2_id, h.p2_parent_id] AS visited
		FROM hop2 h
		WHERE h.p2_type <> 'Series' AND h.p2_parent_id IS NOT NULL
			AND NOT h.p2_parent_id = ANY(ARRAY[h.ep_id, h.p1_id, h.p2_id])
		UNION
		SELECT walk.ep_id, parent.parent_id, parent.library_id,
			COALESCE(walk.seen_season, CASE WHEN parent.type = 'Season' THEN parent.index_number ELSE NULL::integer END),
			walk.visited || parent.parent_id
		FROM deep_walk walk
		JOIN items parent ON parent.id = walk.id AND parent.library_id = walk.library_id
		WHERE parent.type <> 'Series' AND parent.is_folder AND parent.parent_id IS NOT NULL
			AND NOT parent.parent_id = ANY(walk.visited) AND ` + access.ordinarySQL("parent") + `
	), history_with_series AS MATERIALIZED (
		SELECT h.ep_id, h.p1_id AS series_id, h.library_id, h.p1_sort_name AS series_sort_name,
			h.parent_index_number AS season_number, h.episode_number, h.sort_name,
			h.played, h.playback_position_ticks, h.activity_at
		FROM hop1 h
		WHERE h.p1_type = 'Series'
		UNION ALL
		SELECT h.ep_id, h.p2_id AS series_id, h.library_id, h.p2_sort_name AS series_sort_name,
			COALESCE(h.parent_index_number, h.seen_season) AS season_number, h.episode_number, h.sort_name,
			h.played, h.playback_position_ticks, h.activity_at
		FROM hop2 h
		WHERE h.p2_type = 'Series'
		UNION ALL
		SELECT w.ep_id, s.id AS series_id, s.library_id, s.sort_name AS series_sort_name,
			COALESCE(ep.parent_index_number, w.seen_season) AS season_number, ep.episode_number, ep.sort_name,
			ep.played, ep.playback_position_ticks, ep.activity_at
		FROM deep_walk w
		JOIN items s ON s.id = w.id AND s.library_id = w.library_id
		JOIN history_episodes ep ON ep.id = w.ep_id
		WHERE s.type = 'Series' AND s.is_folder AND ` + access.ordinarySQL("s") + `
	), series_summary AS MATERIALIZED (
		SELECT series_id, library_id, series_sort_name, max(activity_at) AS last_activity
		FROM history_with_series
		GROUP BY series_id, library_id, series_sort_name
	), last_played_cursor AS (
		SELECT DISTINCT ON (series_id)
			series_id, season_number, episode_number, lower(sort_name) AS sort_key, ep_id
		FROM history_with_series
		WHERE played
		ORDER BY series_id,
			season_number DESC NULLS FIRST, episode_number DESC NULLS FIRST,
			lower(sort_name) DESC NULLS FIRST, ep_id DESC
	), partial_cursor AS (
		SELECT DISTINCT ON (series_id)
			series_id, season_number, episode_number, lower(sort_name) AS sort_key, ep_id
		FROM history_with_series
		WHERE NOT played AND playback_position_ticks > 0
		ORDER BY series_id, activity_at DESC NULLS LAST,
			season_number ASC NULLS LAST, episode_number ASC NULLS LAST,
			lower(sort_name) ASC NULLS LAST, ep_id ASC
	), series_cursors AS MATERIALIZED (
		SELECT s.series_id, s.library_id, s.series_sort_name, s.last_activity,
			(lp.series_id IS NOT NULL) AS has_lp,
			lp.season_number AS lp_season, lp.episode_number AS lp_episode,
			lp.sort_key AS lp_sort_key, lp.ep_id AS lp_id,
			(pc.series_id IS NOT NULL) AS has_pc,
			pc.season_number AS pc_season, pc.episode_number AS pc_episode,
			pc.sort_key AS pc_sort_key, pc.ep_id AS pc_id
		FROM series_summary s
		LEFT JOIN last_played_cursor lp ON lp.series_id = s.series_id
		LEFT JOIN partial_cursor pc ON pc.series_id = s.series_id
	), level1 AS MATERIALIZED (
		SELECT sc.series_id, sc.library_id, c1.id AS item_id,
			CASE WHEN c1.type = 'Season' THEN c1.index_number ELSE NULL::integer END AS season_number,
			c1.type AS item_type, c1.is_folder,
			c1.index_number AS episode_number, c1.parent_index_number, c1.sort_name
		FROM series_cursors sc
		JOIN items c1 ON c1.parent_id = sc.series_id AND c1.library_id = sc.library_id
		WHERE c1.id <> sc.series_id AND c1.type <> 'Series'
			AND (c1.is_folder OR (c1.type = 'Episode' AND ` + afterCursor(l1SeasonExpr, "c1.index_number", "lower(c1.sort_name)", "c1.id") + `))
			AND ` + access.ordinarySQL("c1") + `
	), level2 AS MATERIALIZED (
		SELECT l1.series_id, l1.library_id, c2.id AS item_id,
			CASE WHEN c2.type = 'Season' THEN c2.index_number ELSE l1.season_number END AS season_number,
			c2.type AS item_type, c2.is_folder,
			c2.index_number AS episode_number, c2.parent_index_number, c2.sort_name
		FROM level1 l1
		JOIN series_cursors sc ON sc.series_id = l1.series_id
		JOIN items c2 ON c2.parent_id = l1.item_id AND c2.library_id = l1.library_id
		WHERE l1.is_folder AND c2.id <> l1.series_id AND c2.id <> l1.item_id AND c2.type <> 'Series'
			AND (c2.is_folder OR (c2.type = 'Episode' AND ` + afterCursor(epSeasonExpr, "c2.index_number", "lower(c2.sort_name)", "c2.id") + `))
			AND ` + access.ordinarySQL("c2") + `
	), deep_tree AS (
		SELECT l2.series_id, l2.item_id, l2.library_id, l2.season_number,
			l2.item_type, l2.is_folder, l2.episode_number, l2.parent_index_number, l2.sort_name
		FROM level2 l2
		WHERE l2.is_folder
		UNION
		SELECT parent.series_id, child.id, child.library_id,
			CASE WHEN child.type = 'Season' THEN child.index_number ELSE parent.season_number END,
			child.type, child.is_folder, child.index_number, child.parent_index_number, child.sort_name
		FROM deep_tree parent
		JOIN items child ON child.parent_id = parent.item_id AND child.library_id = parent.library_id
		WHERE parent.is_folder AND child.id <> parent.series_id AND child.type <> 'Series'
			AND ` + access.ordinarySQL("child") + `
	), eligible_episodes AS (
		SELECT l1.series_id, l1.item_id AS id,
			l1.parent_index_number AS season_number, l1.episode_number, l1.sort_name
		FROM level1 l1
		WHERE NOT l1.is_folder AND l1.item_type = 'Episode'
		UNION ALL
		SELECT l2.series_id, l2.item_id AS id,
			COALESCE(l2.parent_index_number, l2.season_number) AS season_number, l2.episode_number, l2.sort_name
		FROM level2 l2
		WHERE NOT l2.is_folder AND l2.item_type = 'Episode'
		UNION ALL
		SELECT dt.series_id, dt.item_id AS id,
			` + deepSeasonExpr + ` AS season_number, dt.episode_number, dt.sort_name
		FROM deep_tree dt
		JOIN series_cursors sc ON sc.series_id = dt.series_id
		WHERE NOT dt.is_folder AND dt.item_type = 'Episode'
			AND ` + afterCursor(deepSeasonExpr, "dt.episode_number", "lower(dt.sort_name)", "dt.item_id") + `
	), next_up AS (
		SELECT DISTINCT ON (e.series_id)
			e.id, sc.last_activity, sc.series_sort_name, e.series_id,
			1::bigint AS episode_order, 1::bigint AS candidate_rank
		FROM eligible_episodes e
		JOIN series_cursors sc ON sc.series_id = e.series_id
		ORDER BY e.series_id,
			e.season_number ASC NULLS LAST, e.episode_number ASC NULLS LAST,
			lower(e.sort_name) ASC NULLS LAST, e.id ASC
	) `
}
