package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// QueryLibrary serves deterministic single-library browse grids directly
// from normalized PostgreSQL 17 partial sort indexes.
func (r *PGRepository) QueryLibrary(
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
	var kinds []ItemKind
	if kind != "" {
		kinds = []ItemKind{kind}
	}
	return r.QueryLongTail(ctx, access, LongTailFilter{
		LibraryIDs: []int64{libraryID},
		Kinds:      kinds,
		SortBy:     sortBy,
		Desc:       desc,
		Offset:     offset,
		Limit:      limit,
	})
}

// QueryLongTail executes deterministic catalog browsing, sorting, and multi-facet
// filtering directly against PostgreSQL 17 indexes.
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

func buildContainerWatchedFromWhereSQL(userArg, extraJoin, extraWhere string) string {
	return fmt.Sprintf(`
		FROM user_container_state ucs%s
		JOIN libraries l ON l.id = ci.library_id
		JOIN catalog_container_counts cic
		  ON cic.container_id = ci.id
		 AND cic.scheme = l.default_ordering_scheme
		WHERE ci.kind IN ('series', 'season', 'album')
		  AND ucs.user_id = %s
		  AND ucs.container_id = ci.id
		  AND ucs.scheme = l.default_ordering_scheme
		  AND ucs.watched_count > 0
		  AND cic.leaf_count > 0
		  AND ucs.watched_count >= cic.leaf_count%s`,
		extraJoin,
		userArg,
		extraWhere,
	)
}

func buildContainerWatchedExistsSQL(userArg string) string {
	return "EXISTS (SELECT 1" + buildContainerWatchedFromWhereSQL(userArg, "", "") + ")"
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
		SELECT ucs.container_id AS item_id%s`,
		userArg,
		baseWhere,
		buildContainerWatchedFromWhereSQL(
			userArg,
			"\n\t\tJOIN catalog_items ci ON ci.id = ucs.container_id",
			"\n\t\t  AND "+baseWhere,
		),
	)
}

func buildLongTailQuery(access UserAccess, filter LongTailFilter) (string, []any, bool) {
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if filter.Limit < 0 {
		filter.Limit = 0
	}

	if access.UserID <= 0 {
		if (filter.Watched != nil && *filter.Watched) || (filter.Favorite != nil && *filter.Favorite) {
			return "", nil, false
		}
		filter.Watched = nil
		filter.Favorite = nil
	}

	// Intersect requested libraries with user's authorized libraries.
	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		seen := make(map[int64]struct{}, len(filter.LibraryIDs))
		for _, id := range filter.LibraryIDs {
			if id <= 0 || !access.AllowsLibrary(id) {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			allowedLibs = append(allowedLibs, id)
		}
		if len(allowedLibs) == 0 {
			return "", nil, false
		}
	} else if !access.AllLibraries {
		for id := range access.AllowedLibraries {
			if id > 0 {
				allowedLibs = append(allowedLibs, id)
			}
		}
		if len(allowedLibs) == 0 {
			return "", nil, false
		}
	}
	slices.Sort(allowedLibs)

	var conds []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	userArg := addArg(access.UserID)

	conds = append(conds, "ci.deleted_at IS NULL")
	if len(allowedLibs) == 1 {
		libArg := addArg(allowedLibs[0])
		conds = append(conds,
			"ci.library_id = "+libArg,
			fmt.Sprintf("EXISTS (SELECT 1 FROM libraries l WHERE l.id = %s AND l.deleted_at IS NULL)", libArg),
		)
	} else if len(allowedLibs) > 1 {
		libArg := addArg(allowedLibs)
		conds = append(conds,
			fmt.Sprintf("ci.library_id = ANY(%s::bigint[])", libArg),
			"EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)",
		)
	} else {
		conds = append(conds, "EXISTS (SELECT 1 FROM libraries l WHERE l.id = ci.library_id AND l.deleted_at IS NULL)")
	}

	kinds := normalizeItemKindStrings(filter.Kinds)
	if len(kinds) == 1 {
		conds = append(conds, "ci.kind = "+addArg(kinds[0]))
	} else if len(kinds) > 1 {
		conds = append(conds, fmt.Sprintf("ci.kind = ANY(%s::text[])", addArg(kinds)))
	}

	blockedTags := normalizeBlockedTagsLower(access.BlockedTags)
	hasAccessFilter := access.MaxParentalRating != nil || len(blockedTags) > 0
	normGenres := normalizeBlockedTagsLower(filter.Genres)
	normTags := normalizeBlockedTagsLower(filter.Tags)
	prefix := strings.TrimSpace(filter.NameStartsWith)
	codec := strings.TrimSpace(filter.Codec)
	hasStaticFacet := len(normGenres) > 0 ||
		len(normTags) > 0 ||
		filter.EntityID > 0 ||
		len(filter.Years) > 0 ||
		filter.YearMin != nil ||
		filter.YearMax != nil ||
		prefix != "" ||
		codec != "" ||
		filter.MinHeight > 0 ||
		filter.MaxHeight > 0

	// Optional keyset cursor predicate applied strictly to page_ids (never to counted).
	cursorCond := ""
	useKeyset := filter.AfterID > 0
	if useKeyset {
		var valid bool
		cursorCond, valid = buildKeysetCursorSQL(filter.SortBy, filter.Desc, filter.AfterSortKey, filter.AfterID, addArg)
		if !valid {
			return "", nil, false
		}
	}

	buildPageLimitSQL := func() string {
		limitArg := addArg(filter.Limit)
		if useKeyset {
			return "LIMIT " + limitArg
		}
		offsetArg := addArg(filter.Offset)
		return fmt.Sprintf("LIMIT %s OFFSET %s", limitArg, offsetArg)
	}

	appendCursorCond := func(where string) string {
		if cursorCond == "" {
			return where
		}
		if where == "" {
			return cursorCond
		}
		return where + " AND " + cursorCond
	}

	// Fast Path 1: pure Watched / Unwatched without static facets or access filters.
	if !hasAccessFilter && !hasStaticFacet && filter.Watched != nil && filter.Favorite == nil && access.UserID > 0 {
		pageLimitSQL := buildPageLimitSQL()
		orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)
		baseWhere := strings.Join(conds, " AND ")

		if !*filter.Watched {
			countedSQL := fmt.Sprintf(`SELECT GREATEST(
					0,
					(SELECT COUNT(*)::int FROM catalog_items ci WHERE %s) - (
						SELECT COUNT(*)::int
						FROM (%s) w
					)
				)::int AS total_count`, baseWhere, buildUserWatchedItemIDsUnionSQL(userArg, baseWhere))
			if filter.SkipTotal {
				countedSQL = "SELECT -1::int AS total_count"
			}
			selectSQL := fmt.Sprintf(`
				WITH counted AS (
					%s
				),
				page_ids AS (
					SELECT ci.id
					FROM catalog_items ci
					WHERE %s
					  AND NOT %s
					  AND NOT %s
					ORDER BY %s
					%s
				),
				page AS (
					SELECT id, ROW_NUMBER() OVER () AS rn
					FROM page_ids
				),
				%s
				%s`,
				countedSQL,
				appendCursorCond(baseWhere), buildDirectWatchedExistsSQL(userArg), buildContainerWatchedExistsSQL(userArg),
				orderSQL, pageLimitSQL,
				pageDurationsCTE,
				buildCountedPageWithUserTail(userArg, true),
			)
			return selectSQL, args, true
		}

		countedSQL := "SELECT COUNT(*)::int AS total_count FROM matched"
		if filter.SkipTotal {
			countedSQL = "SELECT -1::int AS total_count"
		}
		pageWhere := ""
		if cursorCond != "" {
			pageWhere = "\n\t\t\t\tWHERE " + cursorCond
		}
		selectSQL := fmt.Sprintf(`
			WITH watched_ids AS (%s),
			matched AS (
				SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
				FROM watched_ids w
				JOIN catalog_items ci ON ci.id = w.item_id
			),
			counted AS (%s),
			page_ids AS (
				SELECT ci.id
				FROM matched ci%s
				ORDER BY %s
				%s
			),
			page AS (
				SELECT id, ROW_NUMBER() OVER () AS rn
				FROM page_ids
			),
			%s
			%s`,
			buildUserWatchedItemIDsUnionSQL(userArg, baseWhere),
			countedSQL, pageWhere,
			orderSQL, pageLimitSQL, pageDurationsCTE,
			buildCountedPageWithUserTail(userArg, true),
		)
		return selectSQL, args, true
	}

	// Fast Path 2: pure Favorite=true without static facets or access filters.
	if !hasAccessFilter && !hasStaticFacet && filter.Watched == nil && filter.Favorite != nil && *filter.Favorite && access.UserID > 0 {
		pageLimitSQL := buildPageLimitSQL()
		orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)
		baseWhere := strings.Join(conds, " AND ")

		countedSQL := "SELECT COUNT(*)::int AS total_count FROM matched"
		if filter.SkipTotal {
			countedSQL = "SELECT -1::int AS total_count"
		}
		pageWhere := ""
		if cursorCond != "" {
			pageWhere = "\n\t\t\tWHERE " + cursorCond
		}
		selectSQL := fmt.Sprintf(`
			WITH matched AS (
				SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
				FROM user_item_state uis
				JOIN catalog_items ci ON ci.id = uis.item_id
				WHERE uis.user_id = %s
				  AND uis.favorite
				  AND %s
			),
			counted AS (%s),
			page_ids AS (
				SELECT ci.id
				FROM matched ci%s
				ORDER BY %s
				%s
			),
			page AS (
				SELECT id, ROW_NUMBER() OVER () AS rn
				FROM page_ids
			),
			%s
			%s`,
			userArg, baseWhere,
			countedSQL, pageWhere,
			orderSQL, pageLimitSQL, pageDurationsCTE,
			buildCountedPageWithUserTail(userArg, true),
		)
		return selectSQL, args, true
	}

	if access.MaxParentalRating != nil {
		p := addArg(*access.MaxParentalRating)
		conds = append(conds, fmt.Sprintf("(ci.parental_rating IS NULL OR ci.parental_rating <= %s)", p))
	}

	if len(blockedTags) > 0 {
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", p))
	}
	if len(normGenres) > 0 {
		p := addArg(normGenres)
		conds = append(conds, fmt.Sprintf("ci.genres && %s::text[]", p))
	}
	if len(normTags) > 0 {
		p := addArg(normTags)
		conds = append(conds, tagsMatchSQL("ci.tags", p))
	}
	if filter.EntityID > 0 {
		conds = append(conds, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM item_entities ie WHERE ie.item_id = ci.id AND ie.entity_id = %s)",
			addArg(filter.EntityID),
		))
	}
	if len(filter.Years) > 0 {
		conds = append(conds, fmt.Sprintf("ci.release_year = ANY(%s::smallint[])", addArg(filter.Years)))
	}
	if filter.YearMin != nil {
		conds = append(conds, fmt.Sprintf("ci.release_year >= %s", addArg(*filter.YearMin)))
	}
	if filter.YearMax != nil {
		conds = append(conds, fmt.Sprintf("ci.release_year <= %s", addArg(*filter.YearMax)))
	}
	if prefix != "" {
		if prefix == "#" {
			conds = append(conds, `ci.sort_title ~ '^[^[:alpha:]]'`)
		} else {
			p := addArg(escapeILIKE(strings.ToLower(prefix)) + "%")
			conds = append(conds, fmt.Sprintf(`lower(ci.sort_title) COLLATE "C" LIKE %s ESCAPE '\'`, p))
		}
	}
	if codec != "" {
		conds = append(conds, fmt.Sprintf("ci.primary_video_codec = lower(%s)", addArg(codec)))
	}
	if filter.MinHeight > 0 {
		conds = append(conds, fmt.Sprintf("ci.max_video_height >= %s", addArg(filter.MinHeight)))
	}
	if filter.MaxHeight > 0 {
		conds = append(conds, fmt.Sprintf("ci.max_video_height > 0 AND ci.max_video_height <= %s", addArg(filter.MaxHeight)))
	}

	if filter.Watched != nil {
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

	whereSQL := strings.Join(conds, " AND ")
	pageLimitSQL := buildPageLimitSQL()
	orderSQL := buildOrderByClause(filter.SortBy, filter.Desc)

	// Fast Path 3: unfiltered library browse streams partial sort indexes directly
	// without materializing a doubly-referenced matched CTE, stopping after LIMIT+OFFSET
	// or keyset cursor seek.
	if !hasStaticFacet && !hasAccessFilter && filter.Watched == nil && filter.Favorite == nil {
		countedSQL := fmt.Sprintf("SELECT COUNT(*)::int AS total_count FROM catalog_items ci WHERE %s", whereSQL)
		if filter.SkipTotal {
			countedSQL = "SELECT -1::int AS total_count"
		}
		selectSQL := fmt.Sprintf(`
			WITH counted AS (
				%s
			),
			page_ids AS (
				SELECT ci.id
				FROM catalog_items ci
				WHERE %s
				ORDER BY %s
				%s
			),
			page AS (
				SELECT id, ROW_NUMBER() OVER () AS rn
				FROM page_ids
			),
			%s
			%s`,
			countedSQL, appendCursorCond(whereSQL), orderSQL, pageLimitSQL, pageDurationsCTE,
			buildCountedPageWithUserTail(userArg, access.UserID > 0),
		)
		return selectSQL, args, true
	}

	if filter.SkipTotal {
		selectSQL := fmt.Sprintf(`
			WITH counted AS (SELECT -1::int AS total_count),
			page_ids AS (
				SELECT ci.id
				FROM catalog_items ci
				WHERE %s
				ORDER BY %s
				%s
			),
			page AS (
				SELECT id, ROW_NUMBER() OVER () AS rn
				FROM page_ids
			),
			%s
			%s`,
			appendCursorCond(whereSQL), orderSQL, pageLimitSQL, pageDurationsCTE,
			buildCountedPageWithUserTail(userArg, access.UserID > 0),
		)
		return selectSQL, args, true
	}

	pageWhere := ""
	if cursorCond != "" {
		pageWhere = "\n\t\t\tWHERE " + cursorCond
	}
	selectSQL := fmt.Sprintf(`
		WITH matched AS (
			SELECT ci.id, ci.sort_title, ci.added_at, ci.premiere_date, ci.release_year, ci.community_rating
			FROM catalog_items ci
			WHERE %s
		),
		counted AS (SELECT COUNT(*)::int AS total_count FROM matched),
		page_ids AS (
			SELECT ci.id
			FROM matched ci%s
			ORDER BY %s
			%s
		),
		page AS (
			SELECT id, ROW_NUMBER() OVER () AS rn
			FROM page_ids
		),
		%s
		%s`,
		whereSQL, pageWhere, orderSQL, pageLimitSQL, pageDurationsCTE,
		buildCountedPageWithUserTail(userArg, access.UserID > 0),
	)
	return selectSQL, args, true
}

func buildKeysetCursorSQL(
	sortBy SortField,
	desc bool,
	afterSortKey string,
	afterID int64,
	addArg func(any) string,
) (string, bool) {
	op := ">"
	if desc {
		op = "<"
	}
	idArg := addArg(afterID)

	switch sortBy {
	case SortByAddedAt:
		ts, ok := parseAddedAtCursor(afterSortKey)
		if !ok {
			return "", false
		}
		tsArg := addArg(ts)
		return fmt.Sprintf("(ci.added_at, ci.id) %s (%s::timestamptz, %s)", op, tsArg, idArg), true

	case SortByPremiereDate:
		pd, ry, ok := parsePremiereDateCursor(afterSortKey)
		if !ok {
			return "", false
		}
		switch {
		case pd != nil && ry != nil:
			pdArg := addArg(*pd)
			ryArg := addArg(*ry)
			return fmt.Sprintf(
				"(ci.premiere_date %s %s::date OR (ci.premiere_date = %s::date AND (ci.release_year %s %s OR (ci.release_year = %s AND ci.id %s %s) OR ci.release_year IS NULL)) OR ci.premiere_date IS NULL)",
				op, pdArg, pdArg, op, ryArg, ryArg, op, idArg,
			), true
		case pd != nil && ry == nil:
			pdArg := addArg(*pd)
			return fmt.Sprintf(
				"(ci.premiere_date %s %s::date OR (ci.premiere_date = %s::date AND ci.release_year IS NULL AND ci.id %s %s) OR ci.premiere_date IS NULL)",
				op, pdArg, pdArg, op, idArg,
			), true
		case pd == nil && ry != nil:
			ryArg := addArg(*ry)
			return fmt.Sprintf(
				"(ci.premiere_date IS NULL AND (ci.release_year %s %s OR (ci.release_year = %s AND ci.id %s %s) OR ci.release_year IS NULL))",
				op, ryArg, ryArg, op, idArg,
			), true
		default:
			return fmt.Sprintf("(ci.premiere_date IS NULL AND ci.release_year IS NULL AND ci.id %s %s)", op, idArg), true
		}

	case SortByCommunityRating:
		if afterSortKey == "" {
			return fmt.Sprintf("(ci.community_rating IS NULL AND ci.id %s %s)", op, idArg), true
		}
		f, err := strconv.ParseFloat(afterSortKey, 32)
		if err != nil {
			return "", false
		}
		rArg := addArg(float32(f))
		return fmt.Sprintf(
			"(ci.community_rating %s %s::real OR (ci.community_rating = %s::real AND ci.id %s %s) OR ci.community_rating IS NULL)",
			op, rArg, rArg, op, idArg,
		), true

	default: // SortBySortTitle
		keyArg := addArg(strings.ToLower(afterSortKey))
		return fmt.Sprintf(`(lower(ci.sort_title) COLLATE "C", ci.id) %s (%s::text COLLATE "C", %s)`, op, keyArg, idArg), true
	}
}

// QuerySeriesDrillDown queries seasons of seriesID (when seasonID == 0) or
// episodes of seasonID (when seasonID > 0) directly from PostgreSQL 17, enforcing
// library grants, MaxParentalRating, BlockedTags, and user playstate hydration.
func (r *PGRepository) QuerySeriesDrillDown(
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
		// Match SeriesDrillDown: flat series with no seasons fall back to direct episodes.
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

// QueryAlbumDrillDown returns ordered tracks belonging to albumID directly
// from PostgreSQL 17 with RBAC checks and user playstate hydration.
func (r *PGRepository) QueryAlbumDrillDown(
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
	if blockedTags := normalizeBlockedTagsLower(access.BlockedTags); len(blockedTags) > 0 {
		p := addArg(blockedTags)
		conds = append(conds, blockedTagsNotMatchSQL("ci.tags", p))
	}

	selectSQL := fmt.Sprintf(`
		WITH page AS (
			SELECT ci.id, ROW_NUMBER() OVER (ORDER BY co.group_num ASC, co.item_num ASC, ci.id ASC) AS rn
			FROM catalog_items ci
			JOIN libraries l ON l.id = ci.library_id
			JOIN catalog_orderings co ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
			WHERE %s
		),
		%s
		%s`,
		strings.Join(conds, " AND "), pageDurationsCTE,
		buildPageItemWithUserTail(userArg, access.UserID > 0))
	return selectSQL, args
}

// QueryItemSummary loads a single compact ItemSummary directly from PostgreSQL 17
// with RBAC checks (library grant, MaxParentalRating, BlockedTags) and user playstate hydration.
func (r *PGRepository) QueryItemSummary(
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
	` + liveContainerCountJoinSQL + `
	LEFT JOIN user_container_state ucs ON ucs.user_id = $2 AND ucs.container_id = ci.id AND ucs.scheme = l.default_ordering_scheme`
	}
	return fmt.Sprintf(`
	WITH item_durations AS (
		SELECT DISTINCT ON (mv.item_id)
			mv.item_id,
			mv.duration_ms
		FROM media_versions mv
		WHERE mv.item_id = $1 AND mv.primary_asset_id IS NOT NULL
		ORDER BY mv.item_id, mv.is_default DESC, mv.id ASC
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
	LEFT JOIN user_item_state uis ON uis.item_id = ci.id AND uis.user_id = $2%s
	LEFT JOIN item_durations dur ON dur.item_id = ci.id
	WHERE ci.id = $1 AND ci.deleted_at IS NULL
`, watchedExpr, lastPlayedExpr, rollupCols, rollupJoin)
}
