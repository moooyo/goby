package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/kernel/textfold"
)

// QueryLibraryFallback serves single-library browse queries directly from normalized
// PostgreSQL 17 indexes when embedded Tantivy search is not attached or warming up.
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

	selectSQL, args := buildLibraryFallbackQuery(access, libraryID, kind, sortBy, desc, offset, limit)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: fallback query library %d: %w", libraryID, err)
	}
	defer rows.Close()

	var (
		items []ItemSummary
		total int
	)
	for rows.Next() {
		it, rowTotal, hasItem, err := scanPagedItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("catalog: scan fallback item: %w", err)
		}
		total = rowTotal
		if hasItem {
			items = append(items, it)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func buildLibraryFallbackQuery(
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) (string, []any) {
	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	libArg := addArg(libraryID)
	conds = append(conds,
		"ci.library_id = "+libArg,
		"ci.deleted_at IS NULL",
	)
	var kindArg string
	if kind != "" {
		kindArg = addArg(string(kind))
		conds = append(conds, "ci.kind = "+kindArg)
	}
	hasAccessFilter := false
	if access.MaxParentalRating != nil {
		hasAccessFilter = true
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	matchedMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		hasAccessFilter = true
		matchedMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}

	whereSQL := strings.Join(conds, " AND ")
	userArg := addArg(access.UserID)
	limitArg := addArg(limit)
	offsetArg := addArg(offset)
	orderSQL := buildOrderByClause(sortBy, desc)

	// Query catalog_items directly inside page (never through a doubly-referenced
	// CTE) so PostgreSQL 17 uses partial sort indexes and stops after LIMIT rows.
	// Use O(1) trigger-maintained library_item_counts when no per-user rating/tag
	// filter restricts the count.
	var countedSQL string
	if !hasAccessFilter {
		if kindArg != "" {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT item_count FROM library_item_counts WHERE library_id = %s AND kind = %s), 0)::int AS total_count)`,
				libArg, kindArg,
			)
		} else {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE library_id = %s), 0)::int AS total_count)`,
				libArg,
			)
		}
	} else {
		countedSQL = fmt.Sprintf(
			`counted AS (SELECT COUNT(*)::int AS total_count FROM catalog_items ci %s WHERE %s)`,
			matchedMetaJoin, whereSQL,
		)
	}

	selectSQL := fmt.Sprintf(`
		WITH %s,
		page_ids AS (
			SELECT ci.id
			FROM catalog_items ci
			%s
			WHERE %s
			ORDER BY %s
			LIMIT %s OFFSET %s
		),
		page AS (
			SELECT id, ROW_NUMBER() OVER () AS rn
			FROM page_ids
		),
		%s
		%s`,
		countedSQL, matchedMetaJoin, whereSQL, orderSQL, limitArg, offsetArg, pageDurationsCTE,
		buildCountedPageWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
}

// QueryLongTail executes arbitrary multi-facet queries (genre, tags, person/entity,
// release year range, video codec/resolution, watched/favorite state) directly
// against PostgreSQL 17 indexes using a single MVCC-consistent CTE query.
func (r *PGRepository) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if err := r.ensurePool(); err != nil {
		return nil, 0, err
	}
	selectSQL, args, ok := buildLongTailQuery(access, filter)
	if !ok {
		return nil, 0, nil
	}

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("catalog: long-tail query: %w", err)
	}
	defer rows.Close()

	var (
		items []ItemSummary
		total int
	)
	for rows.Next() {
		it, rowTotal, hasItem, err := scanPagedItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("catalog: scan long-tail item: %w", err)
		}
		total = rowTotal
		if hasItem {
			items = append(items, it)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func buildDirectWatchedExistsSQL(userArg string) string {
	return fmt.Sprintf(
		"EXISTS (SELECT 1 FROM user_item_state uis WHERE uis.user_id = %s AND uis.item_id = ci.id AND uis.watched)",
		userArg,
	)
}

func buildContainerWatchedExistsSQL(userArg string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM user_container_state ucs
		JOIN libraries l ON l.id = ci.library_id
		JOIN container_item_counts cic
		  ON cic.container_id = ci.id
		 AND cic.scheme = l.default_ordering_scheme
		WHERE ucs.user_id = %s
		  AND ucs.container_id = ci.id
		  AND ucs.scheme = l.default_ordering_scheme
		  AND cic.total_count > 0
		  AND ucs.watched_count >= cic.total_count
	)`, userArg)
}

func buildUserWatchedItemIDsUnionSQL(userArg, baseWhere string) string {
	return fmt.Sprintf(`
		SELECT uis.item_id AS item_id
		FROM user_item_state uis
		JOIN catalog_items ci ON ci.id = uis.item_id
		WHERE uis.user_id = %s
		  AND uis.watched
		  AND %s
		UNION
		SELECT ucs.container_id AS item_id
		FROM user_container_state ucs
		JOIN catalog_items ci ON ci.id = ucs.container_id
		JOIN libraries l ON l.id = ci.library_id
		JOIN container_item_counts cic
		  ON cic.container_id = ci.id
		 AND cic.scheme = l.default_ordering_scheme
		WHERE ucs.user_id = %s
		  AND ucs.scheme = l.default_ordering_scheme
		  AND cic.total_count > 0
		  AND ucs.watched_count >= cic.total_count
		  AND %s`,
		userArg, baseWhere, userArg, baseWhere,
	)
}

func buildLongTailQuery(access UserAccess, filter LongTailFilter) (string, []any, bool) {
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
			return "", nil, false
		}
	} else if !access.AllLibraries {
		for id := range access.AllowedLibraries {
			allowedLibs = append(allowedLibs, id)
		}
		if len(allowedLibs) == 0 {
			return "", nil, false
		}
	}

	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)

	var (
		libCondForCount  string
		kindCondForCount string
	)
	conds = append(conds, "ci.deleted_at IS NULL")
	if len(allowedLibs) == 1 {
		libArg := addArg(allowedLibs[0])
		conds = append(conds, "ci.library_id = "+libArg)
		libCondForCount = "library_id = " + libArg
	} else if len(allowedLibs) > 1 {
		libArg := addArg(allowedLibs)
		conds = append(conds, fmt.Sprintf("ci.library_id = ANY(%s)", libArg))
		libCondForCount = fmt.Sprintf("library_id = ANY(%s)", libArg)
	}
	if len(filter.Kinds) == 1 {
		kindArg := addArg(string(filter.Kinds[0]))
		conds = append(conds, "ci.kind = "+kindArg)
		kindCondForCount = "kind = " + kindArg
	} else if len(filter.Kinds) > 1 {
		ks := make([]string, len(filter.Kinds))
		for i, k := range filter.Kinds {
			ks[i] = string(k)
		}
		kindArg := addArg(ks)
		conds = append(conds, fmt.Sprintf("ci.kind = ANY(%s)", kindArg))
		kindCondForCount = fmt.Sprintf("kind = ANY(%s)", kindArg)
	}
	hasAccessFilter := access.MaxParentalRating != nil || len(normalizeBlockedTagsLower(access.BlockedTags)) > 0
	normGenres := normalizeBlockedTagsLower(filter.Genres)
	normTags := normalizeBlockedTagsLower(filter.Tags)
	hasComplexFacet := len(normTags) > 0 ||
		filter.EntityID != 0 ||
		filter.YearMin != nil ||
		filter.YearMax != nil ||
		strings.TrimSpace(filter.NameStartsWith) != "" ||
		filter.Codec != "" ||
		filter.MinHeight > 0 ||
		filter.MaxHeight > 0 ||
		filter.Favorite != nil

	// Hot-facet fast path when no per-user access filter or complex multi-facet
	// predicate restricts the query (multi-facet browsing runs in Tantivy).
	if !hasAccessFilter && !hasComplexFacet {
		// Unwatched / Watched grid (e.g. IsPlayed=false or IsPlayed=true):
		// For unwatched: O(1) library_item_counts minus user's watched count
		// (via user_item_state_watched_idx) + streaming NOT EXISTS anti-join
		// stopping immediately at LIMIT + OFFSET instead of sorting 50k rows.
		// For watched: drive directly from user_item_state_watched_idx instead
		// of scanning the full library.
		if filter.Watched != nil && len(normGenres) == 0 && len(filter.Years) == 0 && access.UserID > 0 {
			limitArg := addArg(filter.Limit)
			offsetArg := addArg(filter.Offset)
			orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)
			baseWhere := strings.Join(conds, " AND ")

			if !*filter.Watched {
				var countPreds []string
				if libCondForCount != "" {
					countPreds = append(countPreds, libCondForCount)
				}
				if kindCondForCount != "" {
					countPreds = append(countPreds, kindCondForCount)
				}
				var totalLibExpr string
				if len(allowedLibs) == 1 && len(filter.Kinds) == 1 {
					totalLibExpr = fmt.Sprintf(`COALESCE((SELECT item_count FROM library_item_counts WHERE %s), 0)::int`, strings.Join(countPreds, " AND "))
				} else if len(countPreds) > 0 {
					totalLibExpr = fmt.Sprintf(`COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE %s), 0)::int`, strings.Join(countPreds, " AND "))
				} else {
					totalLibExpr = `COALESCE((SELECT SUM(item_count) FROM library_item_counts), 0)::int`
				}
				selectSQL := fmt.Sprintf(`
					WITH counted AS (
						SELECT GREATEST(
							0,
							%s - (
								SELECT COUNT(*)::int
								FROM (%s) w
							)
						)::int AS total_count
					),
					page_ids AS (
						SELECT ci.id
						FROM catalog_items ci
						WHERE %s
						  AND NOT %s
						  AND NOT %s
						ORDER BY %s
						LIMIT %s OFFSET %s
					),
					page AS (
						SELECT id, ROW_NUMBER() OVER () AS rn
						FROM page_ids
					),
					%s
					%s`,
					totalLibExpr, buildUserWatchedItemIDsUnionSQL(userArg, baseWhere),
					baseWhere, buildDirectWatchedExistsSQL(userArg), buildContainerWatchedExistsSQL(userArg),
					orderSQL, limitArg, offsetArg,
					pageDurationsCTE,
					buildCountedPageWithUserTail(userArg, true),
				)
				return selectSQL, args, true
			}

			selectSQL := fmt.Sprintf(`
				WITH watched_ids AS (%s),
				matched AS (
					SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
					FROM watched_ids w
					JOIN catalog_items ci ON ci.id = w.item_id
				),
				counted AS (SELECT COUNT(*)::int AS total_count FROM matched),
				page_ids AS (
					SELECT ci.id
					FROM matched ci
					ORDER BY %s
					LIMIT %s OFFSET %s
				),
				page AS (
					SELECT id, ROW_NUMBER() OVER () AS rn
					FROM page_ids
				),
				%s
				%s`,
				buildUserWatchedItemIDsUnionSQL(userArg, baseWhere),
				orderSQL, limitArg, offsetArg, pageDurationsCTE,
				buildCountedPageWithUserTail(userArg, true),
			)
			return selectSQL, args, true
		}
	}

	hasFacetOrAccessFilter := false
	if access.MaxParentalRating != nil {
		hasFacetOrAccessFilter = true
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}

	needMetaJoin := false
	requireMetaRow := false
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		hasFacetOrAccessFilter = true
		needMetaJoin = true
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}
	if len(normGenres) > 0 {
		hasFacetOrAccessFilter = true
		needMetaJoin = true
		requireMetaRow = true
		p := addArg(normGenres)
		conds = append(conds, fmt.Sprintf("cm.genres && %s::text[]", p))
	}
	if len(normTags) > 0 {
		hasFacetOrAccessFilter = true
		needMetaJoin = true
		requireMetaRow = true
		p := addArg(normTags)
		conds = append(conds, tagsMatchSQL("cm.tags", p))
	}
	if filter.EntityID != 0 {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM item_entities ie WHERE ie.item_id = ci.id AND ie.entity_id = %s)",
			addArg(filter.EntityID),
		))
	}
	if filter.YearMin != nil {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf("ci.release_year >= %s", addArg(*filter.YearMin)))
	}
	if filter.YearMax != nil {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf("ci.release_year <= %s", addArg(*filter.YearMax)))
	}
	if len(filter.Years) > 0 {
		hasFacetOrAccessFilter = true
		conds = append(conds, fmt.Sprintf("ci.release_year = ANY(%s::smallint[])", addArg(filter.Years)))
	}
	if prefix := strings.TrimSpace(filter.NameStartsWith); prefix != "" {
		hasFacetOrAccessFilter = true
		if prefix == "#" {
			conds = append(conds, `COALESCE(NULLIF(btrim(ci.sort_title), ''), btrim(ci.title)) ~ '^[^[:alpha:]]'`)
		} else {
			p := addArg(escapeILIKE(prefix) + "%")
			conds = append(conds, fmt.Sprintf(`(ci.title ILIKE %s ESCAPE '\' OR ci.sort_title ILIKE %s ESCAPE '\')`, p, p))
		}
	}
	if filter.Codec != "" || filter.MinHeight > 0 || filter.MaxHeight > 0 {
		hasFacetOrAccessFilter = true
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
			FROM (
				SELECT ps.asset_id
				FROM media_versions mv
				JOIN playable_segments ps ON ps.version_id = mv.id
				WHERE mv.item_id = ci.id
				UNION ALL
				SELECT ma.id AS asset_id
				FROM media_versions mv
				JOIN media_assets ma ON ma.version_id = mv.id
				WHERE mv.item_id = ci.id
			) va
			JOIN media_assets ma ON ma.id = va.asset_id AND ma.status = 'active'
			JOIN media_streams ms ON ms.asset_id = ma.id
			WHERE %s
		)`, strings.Join(streamConds, " AND ")))
	}

	if filter.Watched != nil {
		hasFacetOrAccessFilter = true
		if *filter.Watched {
			conds = append(conds, fmt.Sprintf(
				"(%s OR %s)",
				buildDirectWatchedExistsSQL(userArg),
				buildContainerWatchedExistsSQL(userArg),
			))
		} else {
			conds = append(conds, fmt.Sprintf(
				"(NOT %s AND NOT %s)",
				buildDirectWatchedExistsSQL(userArg),
				buildContainerWatchedExistsSQL(userArg),
			))
		}
	}
	if filter.Favorite != nil {
		hasFacetOrAccessFilter = true
		if *filter.Favorite {
			conds = append(conds, fmt.Sprintf(
				"EXISTS (SELECT 1 FROM user_item_state uis WHERE uis.user_id = %s AND uis.item_id = ci.id AND uis.favorite)",
				userArg,
			))
		} else {
			conds = append(conds, fmt.Sprintf(
				"NOT EXISTS (SELECT 1 FROM user_item_state uis WHERE uis.user_id = %s AND uis.item_id = ci.id AND uis.favorite)",
				userArg,
			))
		}
	}

	var matchedJoins []string
	if needMetaJoin {
		if requireMetaRow {
			matchedJoins = append(matchedJoins, "JOIN catalog_metadata cm ON cm.item_id = ci.id")
		} else {
			matchedJoins = append(matchedJoins, "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id")
		}
	}

	whereSQL := "TRUE"
	if len(conds) > 0 {
		whereSQL = strings.Join(conds, " AND ")
	}

	limitArg := addArg(filter.Limit)
	offsetArg := addArg(filter.Offset)
	orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)

	// Fast path when no facet or per-user access filter restricts the result set:
	// read total_count in O(1) from trigger-maintained library_item_counts and query
	// catalog_items directly inside page (avoiding a doubly-referenced matched CTE)
	// so PostgreSQL 17 walks partial sort indexes and stops after LIMIT + OFFSET rows.
	if !hasFacetOrAccessFilter {
		var countPreds []string
		if libCondForCount != "" {
			countPreds = append(countPreds, libCondForCount)
		}
		if kindCondForCount != "" {
			countPreds = append(countPreds, kindCondForCount)
		}
		var countedSQL string
		if len(allowedLibs) == 1 && len(filter.Kinds) == 1 {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT item_count FROM library_item_counts WHERE %s), 0)::int AS total_count)`,
				strings.Join(countPreds, " AND "),
			)
		} else if len(countPreds) > 0 {
			countedSQL = fmt.Sprintf(
				`counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_item_counts WHERE %s), 0)::int AS total_count)`,
				strings.Join(countPreds, " AND "),
			)
		} else {
			countedSQL = `counted AS (SELECT COALESCE((SELECT SUM(item_count) FROM library_item_counts), 0)::int AS total_count)`
		}
		selectSQL := fmt.Sprintf(`
			WITH %s,
			page_ids AS (
				SELECT ci.id
				FROM catalog_items ci
				WHERE %s
				ORDER BY %s
				LIMIT %s OFFSET %s
			),
			page AS (
				SELECT id, ROW_NUMBER() OVER () AS rn
				FROM page_ids
			),
			%s
			%s`,
			countedSQL, whereSQL, orderSQL, limitArg, offsetArg, pageDurationsCTE,
			buildCountedPageWithUserTail(userArg, access.UserID > 0))
		return selectSQL, args, true
	}

	selectSQL := fmt.Sprintf(`
		WITH matched AS (
			SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
			FROM catalog_items ci
			%s
			WHERE %s
		),
		counted AS (SELECT COUNT(*)::int AS total_count FROM matched),
		page_ids AS (
			SELECT ci.id
			FROM matched ci
			ORDER BY %s
			LIMIT %s OFFSET %s
		),
		page AS (
			SELECT id, ROW_NUMBER() OVER () AS rn
			FROM page_ids
		),
		%s
		%s`,
		strings.Join(matchedJoins, "\n\t\t\t"), whereSQL, orderSQL, limitArg, offsetArg, pageDurationsCTE,
		buildCountedPageWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args, true
}

// QuerySearchFallback performs case-insensitive ILIKE search on title and original_title
// across authorized libraryIDs directly against PostgreSQL 17 when CQRS shards are degraded
// or unloaded, enforcing kinds, MaxParentalRating, BlockedTags, and user playstate hydration.
func (r *PGRepository) QuerySearchFallback(
	ctx context.Context,
	access UserAccess,
	libraryIDs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	q := strings.TrimSpace(query)
	if q == "" || limit <= 0 || len(libraryIDs) == 0 {
		return nil, nil
	}

	allowedLibs := make([]int64, 0, len(libraryIDs))
	for _, id := range libraryIDs {
		if access.AllowsLibrary(id) {
			allowedLibs = append(allowedLibs, id)
		}
	}
	if len(allowedLibs) == 0 {
		return nil, nil
	}

	selectSQL, args := buildSearchFallbackQuery(access, allowedLibs, q, kinds, limit)

	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: search fallback: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan search fallback item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildSearchFallbackQuery(
	access UserAccess,
	allowedLibs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	var libCond string
	if len(allowedLibs) == 1 {
		libCond = fmt.Sprintf("ci.library_id = %s", addArg(allowedLibs[0]))
	} else {
		libCond = fmt.Sprintf("ci.library_id = ANY(%s)", addArg(allowedLibs))
	}

	conds := []string{
		libCond,
		"ci.deleted_at IS NULL",
	}
	if kindStrs := normalizeItemKindStrings(kinds); len(kindStrs) > 0 {
		conds = append(conds, fmt.Sprintf("ci.kind = ANY(%s::text[])", addArg(kindStrs)))
	}
	if access.MaxParentalRating != nil {
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", addArg(*access.MaxParentalRating)))
	}
	pageMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		pageMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", addArg(blockedTags)))
	}

	folded := textfold.NormalizeSearchText(query)
	tokens := strings.Fields(folded)
	if len(tokens) == 0 {
		tokens = []string{strings.ToLower(strings.TrimSpace(query))}
	}
	for _, tok := range tokens {
		tokArg := addArg("%" + escapeILIKE(tok) + "%")
		conds = append(conds, fmt.Sprintf(
			`(lower(ci.title) LIKE %s ESCAPE '\' OR lower(ci.original_title) LIKE %s ESCAPE '\')`,
			tokArg, tokArg,
		))
	}

	rankQuery := folded
	if rankQuery == "" {
		rankQuery = strings.ToLower(strings.TrimSpace(query))
	}
	lowerQueryArg := addArg(rankQuery)
	limitArg := addArg(limit)

	rankExpr := fmt.Sprintf(`CASE
		WHEN starts_with(lt.t, %s) THEN CASE WHEN lt.t = %s THEN 0 ELSE 1 END
		WHEN ci.original_title <> '' AND starts_with(lower(ci.original_title), %s) THEN CASE WHEN lower(ci.original_title) = %s THEN 0 ELSE 1 END
		ELSE 2
	END`, lowerQueryArg, lowerQueryArg, lowerQueryArg, lowerQueryArg)

	tailSQL := buildPageItemWithUserTail(userArg, access.UserID > 0)
	selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT top.id, ROW_NUMBER() OVER () AS rn
			FROM (
				SELECT ci.id
				FROM catalog_items ci
				%s
				CROSS JOIN LATERAL (SELECT lower(ci.title) AS t) lt
				WHERE %s
				ORDER BY
					%s ASC,
					lower(ci.sort_title) COLLATE "C" ASC,
					ci.id ASC
				LIMIT %s
			) top
		),
		%s
		%s`,
		pageMetaJoin, strings.Join(conds, " AND "),
		rankExpr, limitArg,
		pageDurationsCTE, tailSQL,
	)
	return selectSQL, args
}

// QuerySeriesDrillDownFallback queries seasons of seriesID (when seasonID == 0) or
// episodes of seasonID (when seasonID > 0) directly from PostgreSQL 17 when a library's
// CQRS shard is degraded or unloaded, enforcing library grants, MaxParentalRating,
// BlockedTags, and user playstate hydration.
func (r *PGRepository) QuerySeriesDrillDownFallback(
	ctx context.Context,
	access UserAccess,
	seriesID, seasonID int64,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if seriesID <= 0 {
		return nil, ErrNotFound
	}

	series, err := r.loadItemSummaryRaw(ctx, access.UserID, seriesID)
	if err != nil {
		return nil, err
	}
	if series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&series) {
		return nil, ErrForbidden
	}

	if seasonID == 0 {
		seasons, err := r.querySeriesChildren(ctx, access, series.LibraryID, seriesID, KindSeason, false)
		if err != nil {
			return nil, err
		}
		if len(seasons) > 0 {
			return seasons, nil
		}
		if access.HasItemFilters() {
			var hasAnySeasons bool
			if err := r.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM catalog_items ci
					JOIN libraries l ON l.id = ci.library_id
					JOIN catalog_orderings co
						ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
					WHERE ci.library_id = $1
					  AND ci.deleted_at IS NULL
					  AND ci.kind = 'season'
					  AND (co.series_id = $2 OR co.parent_id = $2)
				)
			`, series.LibraryID, seriesID).Scan(&hasAnySeasons); err != nil {
				return nil, fmt.Errorf("catalog: check series seasons %d: %w", seriesID, err)
			}
			if hasAnySeasons {
				return nil, nil
			}
		}
		// Match CQRS SeriesDrillDown: flat series with no seasons fall back to direct episodes.
		return r.querySeriesChildren(ctx, access, series.LibraryID, seriesID, KindEpisode, false)
	}

	if seasonID < 0 {
		return nil, ErrNotFound
	}
	season, err := r.loadItemSummaryRaw(ctx, access.UserID, seasonID)
	if err != nil {
		return nil, err
	}
	if season.Kind != KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&season) {
		return nil, ErrForbidden
	}

	return r.querySeriesChildren(ctx, access, series.LibraryID, seasonID, KindEpisode, true)
}

// QueryAlbumDrillDownFallback returns ordered tracks belonging to albumID directly
// from PostgreSQL 17 with RBAC checks and user playstate hydration.
func (r *PGRepository) QueryAlbumDrillDownFallback(
	ctx context.Context,
	access UserAccess,
	albumID int64,
) ([]ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if albumID <= 0 {
		return nil, ErrNotFound
	}
	album, err := r.loadItemSummaryRaw(ctx, access.UserID, albumID)
	if err != nil {
		return nil, err
	}
	if album.Kind != KindAlbum {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&album) {
		return nil, ErrForbidden
	}
	return r.querySeriesChildren(ctx, access, album.LibraryID, albumID, KindTrack, true)
}

func (r *PGRepository) querySeriesChildren(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	parentOrSeriesID int64,
	childKind ItemKind,
	byParentOnly bool,
) ([]ItemSummary, error) {
	selectSQL, args := buildSeriesChildrenQuery(access, libraryID, parentOrSeriesID, childKind, byParentOnly)
	rows, err := r.pool.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: series drilldown fallback: %w", err)
	}
	defer rows.Close()

	var items []ItemSummary
	for rows.Next() {
		it, err := scanItemSummaryWithUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("catalog: scan series drilldown fallback item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func buildSeriesChildrenQuery(
	access UserAccess,
	libraryID int64,
	parentOrSeriesID int64,
	childKind ItemKind,
	byParentOnly bool,
) (string, []any) {
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)
	libArg := addArg(libraryID)
	kindArg := addArg(string(childKind))
	refArg := addArg(parentOrSeriesID)

	conds := []string{
		fmt.Sprintf("ci.library_id = %s", libArg),
		"ci.deleted_at IS NULL",
		fmt.Sprintf("ci.kind = %s", kindArg),
	}
	if byParentOnly {
		conds = append(conds, fmt.Sprintf("co.parent_id = %s", refArg))
	} else {
		conds = append(conds, fmt.Sprintf("(co.series_id = %s OR co.parent_id = %s)", refArg, refArg))
	}
	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}
	pageMetaJoin := ""
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		pageMetaJoin = "LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id"
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("cm.tags", p))
	}

	selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT ci.id, ROW_NUMBER() OVER (ORDER BY co.group_num ASC, co.item_num ASC, ci.id ASC) AS rn
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
			%s
			WHERE %s
		),
		%s
		%s`,
		pageMetaJoin, strings.Join(conds, " AND "), pageDurationsCTE,
		buildPageItemWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
}

// QueryItemSummaryFallback loads a single compact ItemSummary directly from PostgreSQL 17
// with RBAC checks (library grant, MaxParentalRating, BlockedTags) and user playstate hydration.
func (r *PGRepository) QueryItemSummaryFallback(
	ctx context.Context,
	access UserAccess,
	itemID int64,
) (ItemSummary, error) {
	if err := r.ensurePool(); err != nil {
		return ItemSummary{}, err
	}
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	it, err := r.loadItemSummaryRaw(ctx, access.UserID, itemID)
	if err != nil {
		return ItemSummary{}, err
	}
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	return it, nil
}

func buildItemSummaryRawSQL(includeRollup bool) string {
	watchedExpr := `COALESCE(uis.watched, FALSE)`
	lastPlayedExpr := `uis.last_played_at`
	rollupCols := noRollupSelectColsSQL
	rollupJoin := ""
	if includeRollup {
		watchedExpr = rollupWatchedExprSQL
		lastPlayedExpr = `COALESCE(uis.last_played_at, ucs.last_played_at)`
		rollupCols = rollupSelectColsSQL
		rollupJoin = `
	LEFT JOIN container_item_counts cic ON cic.container_id = ci.id AND cic.scheme = l.default_ordering_scheme
	LEFT JOIN user_container_state ucs ON ucs.user_id = $2 AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme`
	}
	return fmt.Sprintf(`
	WITH item_durations AS (
		SELECT DISTINCT ON (vps.item_id)
			vps.item_id,
			vps.duration_ms
		FROM v_version_playable_summary vps
		WHERE vps.item_id = $1
		ORDER BY vps.item_id, vps.is_default DESC, vps.version_id ASC
	)
	SELECT `+itemSummarySelectCols+`,
		%s,
		COALESCE(uis.position_ms, 0),
		COALESCE(uis.play_count, 0),
		COALESCE(uis.favorite, FALSE),
		%s,
		%s
	FROM catalog_items ci
	JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
	LEFT JOIN catalog_metadata cm ON cm.item_id = ci.id
	LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = $2%s
	LEFT JOIN item_durations dur ON dur.item_id = ci.id
	WHERE ci.id = $1 AND ci.deleted_at IS NULL
`, watchedExpr, lastPlayedExpr, rollupCols, rollupJoin)
}
